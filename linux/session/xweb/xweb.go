// Package xweb speaks xweb_use, the automation server inside WeChatAppEx's
// browser process. A browser started with libwmpf_use.so opens a loopback
// WebSocket endpoint when the trigger file appears and announces it in
// xweb_use_endpoint.json. The endpoint takes JSON requests {"id", "method",
// "params"} and answers with the same id; a message whose id is nobody's
// request is an event. The XWeb.* commands launch applets without a launch
// envelope, evaluate script, route, inject input and report pages.
package xweb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// EndpointFile is the name a browser announces its server under.
const EndpointFile = "xweb_use_endpoint.json"

// Endpoint is the announcement: the browser's pid and the WebSocket URL,
// whose query carries the token the server checks.
type Endpoint struct {
	PID      int    `json:"pid"`
	Endpoint string `json:"endpoint"`
}

// EndpointPaths lists the files a browser may announce itself in: the temp
// directory of the environment it runs in, then /tmp.
func EndpointPaths() []string {
	var out []string
	for _, dir := range []string{os.Getenv("TMPDIR"), "/tmp"} {
		if dir == "" {
			continue
		}
		p := filepath.Join(dir, EndpointFile)
		if len(out) == 0 || out[len(out)-1] != p {
			out = append(out, p)
		}
	}
	return out
}

// ReadEndpoint returns the announcement of the browser pid in paths, or an
// error naming the reason while no file names it.
func ReadEndpoint(pid int, paths ...string) (Endpoint, error) {
	if len(paths) == 0 {
		paths = EndpointPaths()
	}
	var last error = os.ErrNotExist
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				last = err
			}
			continue
		}
		var ep Endpoint
		if err := json.Unmarshal(data, &ep); err != nil || ep.Endpoint == "" {
			last = fmt.Errorf("%s: malformed announcement", p)
			continue
		}
		if ep.PID != pid {
			last = fmt.Errorf("%s names pid %d, not %d", p, ep.PID, pid)
			continue
		}
		return ep, nil
	}
	return Endpoint{}, last
}

// FindEndpoint waits until the browser pid has announced its server or ctx ends.
func FindEndpoint(ctx context.Context, pid int) (Endpoint, error) {
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		ep, err := ReadEndpoint(pid)
		if err == nil {
			return ep, nil
		}
		select {
		case <-ctx.Done():
			return Endpoint{}, fmt.Errorf("browser %d announced no xweb_use endpoint: %w", pid, ctx.Err())
		case <-tick.C:
		}
	}
}

// RequestServer writes the trigger file: while it exists, a browser started
// with libwmpf_use.so and WMPF_USE_TRIGGER=trigger starts the server and
// removes the file.
func RequestServer(trigger string) error {
	return os.WriteFile(trigger, []byte("1\n"), 0o600)
}

// ReplyError is an answer that carries an error object instead of a result.
type ReplyError struct {
	Method  string
	Message string
}

func (e *ReplyError) Error() string { return e.Method + ": " + e.Message }

var errClosed = errors.New("xweb_use connection closed")

type reply struct {
	raw json.RawMessage
	err error
}

type pendingCall struct {
	ch     chan reply
	method string
}

// Client is one connection to a browser's xweb_use server. Calls run
// concurrently; each waits for the answer with its own id.
type Client struct {
	conn           *websocket.Conn
	next           atomic.Int64
	write          sync.Mutex
	mu             sync.Mutex
	pending        map[string]pendingCall
	listeners      []chan json.RawMessage
	closed         chan struct{}
	closeOnce      sync.Once
	retryDelay     time.Duration
	launchRetryFor time.Duration
}

// Dial connects to the announced endpoint.
func Dial(ctx context.Context, ep Endpoint) (*Client, error) {
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, ep.Endpoint, nil)
	if err != nil {
		return nil, err
	}
	c := &Client{conn: conn, pending: map[string]pendingCall{}, closed: make(chan struct{}), retryDelay: 3 * time.Second,
		launchRetryFor: time.Minute}
	go c.readLoop()
	return c, nil
}

// Events returns a channel receiving every event the browser sends; an event
// is dropped when the channel's 256 slots are taken.
func (c *Client) Events() <-chan json.RawMessage {
	ch := make(chan json.RawMessage, 256)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.listeners = append(c.listeners, ch)
	return ch
}

// Call sends one request and waits for its answer.
func (c *Client) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case <-c.closed:
		return nil, errClosed
	default:
	}
	id := strconv.FormatInt(c.next.Add(1), 10)
	msg := map[string]any{"id": json.Number(id), "method": method}
	if params != nil {
		msg["params"] = params
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	ch := make(chan reply, 1)
	c.mu.Lock()
	c.pending[id] = pendingCall{ch: ch, method: method}
	c.mu.Unlock()
	c.write.Lock()
	err = c.conn.WriteMessage(websocket.TextMessage, data)
	c.write.Unlock()
	if err != nil {
		c.forget(id)
		c.fail(err)
		return nil, fmt.Errorf("%w: %v", errClosed, err)
	}
	select {
	case r := <-ch:
		return r.raw, r.err
	case <-ctx.Done():
		c.forget(id)
		return nil, ctx.Err()
	case <-c.closed:
		return nil, errClosed
	}
}

func (c *Client) forget(id string) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

type wireReply struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (c *Client) readLoop() {
	for {
		_, data, err := c.conn.ReadMessage()
		if err != nil {
			c.fail(err)
			return
		}
		var head wireReply
		if json.Unmarshal(data, &head) != nil || len(head.ID) == 0 || string(head.ID) == "null" {
			c.emit(data)
			continue
		}
		c.mu.Lock()
		call, ok := c.pending[string(head.ID)]
		delete(c.pending, string(head.ID))
		c.mu.Unlock()
		if !ok {
			c.emit(data)
			continue
		}
		var body struct {
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(data, &body); err != nil {
			call.ch <- reply{err: err}
		} else if body.Error != nil {
			call.ch <- reply{err: &ReplyError{Method: call.method, Message: body.Error.Message}}
		} else {
			call.ch <- reply{raw: body.Result}
		}
	}
}

func (c *Client) emit(data []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ch := range c.listeners {
		select {
		case ch <- json.RawMessage(data):
		default:
		}
	}
}

func (c *Client) fail(cause error) {
	c.closeOnce.Do(func() {
		close(c.closed)
		c.conn.Close()
		c.mu.Lock()
		for id, call := range c.pending {
			call.ch <- reply{err: fmt.Errorf("%w: %v", errClosed, cause)}
			delete(c.pending, id)
		}
		c.mu.Unlock()
	})
}

// Close ends the connection; calls still waiting fail with errClosed.
func (c *Client) Close() error {
	c.fail(errors.New("closed by the client"))
	return nil
}

// LaunchParams is XWeb.LaunchApplet's request.
type LaunchParams struct {
	AppID       string `json:"app_id"`
	VersionType int    `json:"version_type"`
	EntryURL    string `json:"entry_url,omitempty"`
	Headless    int    `json:"headless,omitempty"`
}

// loggingIn recognises the plain failure of a runtime that is still logging
// in; it clears by itself once the login has gone through.
func loggingIn(err error) bool {
	var re *ReplyError
	return errors.As(err, &re) && re.Message == "小程序启动失败: Failed"
}

// Launch asks for an applet, retrying the login failure for up to a minute.
func (c *Client) Launch(ctx context.Context, p LaunchParams) (json.RawMessage, error) {
	deadline := time.Now().Add(c.launchRetryFor)
	for {
		result, err := c.Call(ctx, "XWeb.LaunchApplet", p)
		if err == nil || !loggingIn(err) || time.Now().After(deadline) {
			return result, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(c.retryDelay):
		}
	}
}

// Capabilities returns XWeb.getCapabilities. The server leaves it unanswered
// while it is still attaching, so an unanswered call is asked again.
func (c *Client) Capabilities(ctx context.Context) (json.RawMessage, error) {
	var err error
	for range 8 {
		once, cancel := context.WithTimeout(ctx, 5*time.Second)
		var result json.RawMessage
		result, err = c.Call(once, "XWeb.getCapabilities", struct{}{})
		cancel()
		if err == nil || !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			return result, err
		}
	}
	return nil, fmt.Errorf("the xweb_use server did not answer getCapabilities: %w", err)
}
