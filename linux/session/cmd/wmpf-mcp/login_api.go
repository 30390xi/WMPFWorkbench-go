package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"wmpf-lab/session/toolkit"
)

// loginAPI exposes the login tool's QR flow over plain loopback HTTP so a
// project can embed the WeChat authorization without an MCP client:
//
//	POST /api/login              start (default) or forward action/login_id/timeout_seconds
//	GET  /api/login/status       poll ?login_id= (defaults to the last login started here)
//	GET  /api/login/qr.jpg       the current QR as image/jpeg (?login_id= optional)
//	POST /api/login/cancel       stop ?login_id= or {"login_id": "..."}
//
// The MCP port keeps its loopback-only and Origin guards around these routes.
type loginAPI struct {
	tool   toolkit.Tool
	mu     sync.Mutex
	lastID string
}

func newLoginAPI(server *workbench) *loginAPI {
	for _, tool := range server.tools {
		if tool.Name == "login" {
			return &loginAPI{tool: tool}
		}
	}
	return nil
}

func (a *loginAPI) setLast(id string) {
	if id == "" {
		return
	}
	a.mu.Lock()
	a.lastID = id
	a.mu.Unlock()
}

func (a *loginAPI) last() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lastID
}

func (a *loginAPI) idFromRequest(r *http.Request) string {
	if id := strings.TrimSpace(r.URL.Query().Get("login_id")); id != "" {
		return id
	}
	if r.Method == http.MethodPost {
		var body struct {
			LoginID string `json:"login_id"`
		}
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 16<<10))
		_ = json.Unmarshal(raw, &body)
		if id := strings.TrimSpace(body.LoginID); id != "" {
			return id
		}
	}
	return a.last()
}

func (a *loginAPI) call(r *http.Request, args map[string]any) (map[string]any, error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	out, err := a.tool.Call(r.Context(), raw)
	if err != nil {
		return nil, err
	}
	view, ok := out.(map[string]any)
	if !ok {
		return nil, errors.New("login tool returned an unexpected result")
	}
	if id, _ := view["login_id"].(string); id != "" {
		a.setLast(id)
	}
	return view, nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeJSONError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]any{"ok": false, "error": err.Error()})
}

func (a *loginAPI) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/login", func(w http.ResponseWriter, r *http.Request) {
		var args struct {
			Action         string `json:"action"`
			LoginID        string `json:"login_id"`
			Channel        string `json:"channel"`
			Account        string `json:"account"`
			TimeoutSeconds int    `json:"timeout_seconds"`
		}
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		if len(strings.TrimSpace(string(raw))) > 0 {
			decoder := json.NewDecoder(strings.NewReader(string(raw)))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&args); err != nil {
				writeJSONError(w, http.StatusBadRequest, err)
				return
			}
		}
		call := map[string]any{}
		if args.Action != "" {
			call["action"] = args.Action
		}
		if args.LoginID != "" {
			call["login_id"] = args.LoginID
		}
		if args.Channel != "" {
			call["channel"] = args.Channel
		}
		if args.Account != "" {
			call["account"] = args.Account
		}
		if args.TimeoutSeconds != 0 {
			call["timeout_seconds"] = args.TimeoutSeconds
		}
		view, err := a.call(r, call)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err)
			return
		}
		if id, _ := view["login_id"].(string); id != "" {
			view["qr_url"] = "/api/login/qr.jpg?login_id=" + url.QueryEscape(id)
		}
		writeJSON(w, http.StatusOK, view)
	})
	mux.HandleFunc("GET /api/login/status", func(w http.ResponseWriter, r *http.Request) {
		id := a.idFromRequest(r)
		if id == "" {
			writeJSONError(w, http.StatusBadRequest, errors.New("login_id is required"))
			return
		}
		view, err := a.call(r, map[string]any{"action": "status", "login_id": id})
		if err != nil {
			writeJSONError(w, http.StatusNotFound, err)
			return
		}
		view["qr_url"] = "/api/login/qr.jpg?login_id=" + url.QueryEscape(id)
		writeJSON(w, http.StatusOK, view)
	})
	mux.HandleFunc("GET /api/login/qr.jpg", func(w http.ResponseWriter, r *http.Request) {
		id := a.idFromRequest(r)
		if id == "" {
			writeJSONError(w, http.StatusBadRequest, errors.New("login_id is required"))
			return
		}
		view, err := a.call(r, map[string]any{"action": "status", "login_id": id})
		if err != nil {
			writeJSONError(w, http.StatusNotFound, err)
			return
		}
		uri, _ := view["qr_image"].(string)
		contentType := "image/jpeg"
		encoded := ""
		for _, prefix := range []struct{ data, mime string }{
			{"data:image/jpeg;base64,", "image/jpeg"},
			{"data:image/png;base64,", "image/png"},
		} {
			if rest, ok := strings.CutPrefix(uri, prefix.data); ok && rest != "" {
				encoded, contentType = rest, prefix.mime
				break
			}
		}
		if encoded == "" {
			writeJSONError(w, http.StatusNotFound, errors.New("no QR image for this login (state="+strings.TrimSpace(toString(view["state"]))+")"))
			return
		}
		data, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || len(data) == 0 {
			writeJSONError(w, http.StatusInternalServerError, errors.New("QR image encoding is invalid"))
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Length", toString(len(data)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	})
	mux.HandleFunc("POST /api/login/cancel", func(w http.ResponseWriter, r *http.Request) {
		id := a.idFromRequest(r)
		if id == "" {
			writeJSONError(w, http.StatusBadRequest, errors.New("login_id is required"))
			return
		}
		view, err := a.call(r, map[string]any{"action": "cancel", "login_id": id})
		if err != nil {
			writeJSONError(w, http.StatusNotFound, err)
			return
		}
		writeJSON(w, http.StatusOK, view)
	})
	return mux
}

func toString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case int:
		return jsonInt(x)
	default:
		return ""
	}
}

func jsonInt(v int) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}
