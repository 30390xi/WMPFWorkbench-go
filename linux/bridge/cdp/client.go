package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/gorilla/websocket"
)

// Event is one CDP event as it arrived: its method, raw parameters and the
// flattened session it belongs to ("" on the root connection).
type Event struct {
	Method    string
	SessionID string
	Params    json.RawMessage
}

type response struct {
	ID     int64           `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}
type Session struct {
	ws        *websocket.Conn
	mu, write sync.Mutex
	id        int64
	pending   map[int64]chan response
	listeners map[uint64]func(Event)
	listener  uint64
	done      chan struct{}
	once      sync.Once
	Buffer    *Buffer
}

func Dial(ctx context.Context, url string) (*Session, error) {
	dialer := websocket.Dialer{Proxy: nil}
	ws, _, err := dialer.DialContext(ctx, url, nil)
	if err != nil {
		return nil, err
	}
	ws.SetReadLimit(64 << 20)
	s := &Session{ws: ws, pending: map[int64]chan response{}, listeners: map[uint64]func(Event){}, done: make(chan struct{}), Buffer: NewBuffer(4096, 8<<20)}
	go s.pump()
	return s, nil
}

// OnEvent registers listener for every event the connection receives and
// returns the function that removes it. Listeners run on the read loop, so a
// listener must return promptly and must not send a command of its own.
func (s *Session) OnEvent(listener func(Event)) (remove func()) {
	s.mu.Lock()
	s.listener++
	id := s.listener
	s.listeners[id] = listener
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		delete(s.listeners, id)
		s.mu.Unlock()
	}
}

// notify hands event to the listeners registered with OnEvent.
func (s *Session) notify(event Event) {
	s.mu.Lock()
	targets := make([]func(Event), 0, len(s.listeners))
	for _, listener := range s.listeners {
		targets = append(targets, listener)
	}
	s.mu.Unlock()
	for _, listener := range targets {
		listener(event)
	}
}
func (s *Session) pump() {
	defer s.Close()
	for {
		_, raw, err := s.ws.ReadMessage()
		if err != nil {
			return
		}
		var header map[string]json.RawMessage
		if json.Unmarshal(raw, &header) != nil {
			continue
		}
		if header["id"] != nil {
			var r response
			if json.Unmarshal(raw, &r) != nil {
				continue
			}
			s.mu.Lock()
			q := s.pending[r.ID]
			s.mu.Unlock()
			if q != nil {
				select {
				case q <- r:
				default:
				}
			}
		} else if header["method"] != nil {
			var event struct {
				Method    string          `json:"method"`
				SessionID string          `json:"sessionId"`
				Params    json.RawMessage `json:"params"`
			}
			if json.Unmarshal(raw, &event) == nil {
				s.notify(Event{Method: event.Method, SessionID: event.SessionID, Params: event.Params})
				var e map[string]any
				if json.Unmarshal(raw, &e) == nil {
					s.Buffer.Append(e)
				}
			}
		}
	}
}
func (s *Session) Close() {
	if s == nil {
		return
	}
	s.once.Do(func() {
		if s.done != nil {
			close(s.done)
		}
		if s.Buffer != nil {
			s.Buffer.Close()
		}
		if s.ws != nil {
			s.ws.Close()
		}
	})
}

// Done is closed when the connection ended, through Close or by the peer.
func (s *Session) Done() <-chan struct{} { return s.done }
func (s *Session) Send(ctx context.Context, method string, params any, sessionID string) (json.RawMessage, error) {
	select {
	case <-s.done:
		return nil, errors.New("CDP connection closed")
	default:
	}
	s.mu.Lock()
	s.id++
	id := s.id
	q := make(chan response, 1)
	s.pending[id] = q
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.pending, id); s.mu.Unlock() }()
	if params == nil {
		params = map[string]any{}
	}
	message := map[string]any{"id": id, "method": method, "params": params}
	if sessionID != "" {
		message["sessionId"] = sessionID
	}
	s.write.Lock()
	err := s.ws.WriteJSON(message)
	s.write.Unlock()
	if err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.done:
		return nil, errors.New("CDP connection closed")
	case r := <-q:
		if len(r.Error) > 0 && string(r.Error) != "null" {
			return nil, fmt.Errorf("%s: %s", method, r.Error)
		}
		return r.Result, nil
	}
}
