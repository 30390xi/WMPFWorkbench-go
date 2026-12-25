// Package cdptest is a minimal CDP endpoint for the tests of the debug tools:
// it records every command a client sends, answers through a handler the test
// sets, and pushes the events a test wants the client to see.
package cdptest

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/gorilla/websocket"
	"wmpf-lab/bridge/cdp"
)

// Command is one command the server received.
type Command struct {
	ID        int64           `json:"id"`
	Method    string          `json:"method"`
	Params    json.RawMessage `json:"params"`
	SessionID string          `json:"sessionId"`
}

// Handler answers a command with a JSON value; an error becomes a CDP error.
type Handler func(ctx context.Context, method string, params json.RawMessage) (any, error)

// Server is the fake endpoint.
type Server struct {
	URL      string // the WebSocket URL clients dial
	http     *httptest.Server
	mu       sync.Mutex
	commands []Command
	handler  Handler
	seen     chan struct{}
	out      chan []byte
	closed   chan struct{}
	write    sync.Mutex // replies and pushed events share the client socket
	once     sync.Once
}

// New starts a server whose handler answers every command with an empty
// object until the test sets its own.
func New(t testing.TB) *Server {
	t.Helper()
	s := &Server{seen: make(chan struct{}, 1), out: make(chan []byte, 256), closed: make(chan struct{})}
	s.handler = func(context.Context, string, json.RawMessage) (any, error) { return map[string]any{}, nil }
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	s.http = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		go s.writeLoop(conn)
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var cmd Command
			if json.Unmarshal(raw, &cmd) != nil || cmd.Method == "" {
				continue
			}
			s.mu.Lock()
			s.commands = append(s.commands, cmd)
			handler := s.handler
			s.mu.Unlock()
			select {
			case s.seen <- struct{}{}:
			default:
			}
			value, herr := handler(r.Context(), cmd.Method, cmd.Params)
			var reply []byte
			if herr != nil {
				reply, _ = json.Marshal(map[string]any{"id": cmd.ID, "error": map[string]any{"code": -32000, "message": herr.Error()}})
			} else {
				reply, _ = json.Marshal(map[string]any{"id": cmd.ID, "result": value})
			}
			s.write.Lock()
			err = conn.WriteMessage(websocket.TextMessage, reply)
			s.write.Unlock()
			if err != nil {
				return
			}
		}
	}))
	s.URL = "ws" + s.http.URL[len("http"):]
	t.Cleanup(s.Close)
	return s
}

func (s *Server) writeLoop(conn *websocket.Conn) {
	for {
		select {
		case raw := <-s.out:
			s.write.Lock()
			err := conn.WriteMessage(websocket.TextMessage, raw)
			s.write.Unlock()
			if err != nil {
				return
			}
		case <-s.closed:
			return
		}
	}
}

// Close ends the server.
func (s *Server) Close() {
	s.once.Do(func() {
		close(s.closed)
		s.http.Close()
	})
}

// SetHandler replaces the command handler.
func (s *Server) SetHandler(handler Handler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handler = handler
}

// Commands returns the commands received so far.
func (s *Server) Commands() []Command {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Command(nil), s.commands...)
}

// Wait blocks until the server received a command since the last Wait, the
// context ends or a reasonable test deadline passes.
func (s *Server) Wait(ctx context.Context) error {
	select {
	case <-s.seen:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Push sends an event to the client; sessionId is "" on the root connection.
func (s *Server) Push(method string, params any, sessionId string) {
	message := map[string]any{"method": method, "params": params}
	if sessionId != "" {
		message["sessionId"] = sessionId
	}
	raw, err := json.Marshal(message)
	if err != nil {
		return
	}
	select {
	case s.out <- raw:
	default:
	}
}

// Dial connects a cdp.Session to the server.
func (s *Server) Dial(ctx context.Context, t testing.TB) *cdp.Session {
	t.Helper()
	conn, err := cdp.Dial(ctx, s.URL)
	if err != nil {
		t.Fatalf("dialing the fake CDP endpoint: %v", err)
	}
	t.Cleanup(conn.Close)
	return conn
}
