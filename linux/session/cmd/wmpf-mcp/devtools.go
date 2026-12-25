package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// devtoolsFrontend runs a headless Chromium only as a local static server for
// its bundled DevTools frontend. The workbench proxies those static files and
// the CDP WebSocket, so the URL works in any browser that can reach the
// workbench, including when the workbench runs inside a container.
type devtoolsFrontend struct {
	mu      sync.Mutex
	cmd     *exec.Cmd
	exited  chan struct{}
	port    string
	profile string
	logPath string
}

func findDevtoolsBrowser() string {
	candidates := []string{
		"chromium", "chromium-browser", "google-chrome", "google-chrome-stable",
		"microsoft-edge", "microsoft-edge-stable", "msedge",
	}
	for _, name := range candidates {
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
	}
	for _, path := range []string{
		"/usr/bin/chromium", "/usr/bin/chromium-browser", "/usr/bin/google-chrome",
		"/usr/bin/google-chrome-stable", "/usr/bin/microsoft-edge", "/opt/google/chrome/chrome",
	} {
		if st, err := os.Stat(path); err == nil && !st.IsDir() {
			return path
		}
	}
	return ""
}

func processAlive(exited <-chan struct{}) bool {
	if exited == nil {
		return false
	}
	select {
	case <-exited:
		return false
	default:
		return true
	}
}

func verifyDevtoolsFrontend(port string) error {
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}
	resp, err := client.Get("http://127.0.0.1:" + port + "/devtools/inspector.html")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("DevTools 前端返回 HTTP %d", resp.StatusCode)
	}
	return nil
}

func (f *devtoolsFrontend) stopLocked() {
	if f.cmd != nil && f.cmd.Process != nil && processAlive(f.exited) {
		_ = f.cmd.Process.Kill()
		select {
		case <-f.exited:
		case <-time.After(2 * time.Second):
		}
	}
	if f.profile != "" {
		_ = os.RemoveAll(f.profile)
	}
	if f.logPath != "" {
		_ = os.Remove(f.logPath)
	}
	f.cmd, f.exited, f.port, f.profile, f.logPath = nil, nil, "", "", ""
}

// Stop ends only the frontend process this workbench started.
func (f *devtoolsFrontend) Stop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopLocked()
}

// Ensure starts the frontend static server when needed and returns its port.
func (f *devtoolsFrontend) Ensure() (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cmd != nil && f.port != "" && processAlive(f.exited) && verifyDevtoolsFrontend(f.port) == nil {
		return f.port, nil
	}
	f.stopLocked()
	browser := findDevtoolsBrowser()
	if browser == "" {
		return "", errors.New("未找到 Chromium/Chrome/Edge，无法启动本地 DevTools 前端")
	}
	profile, err := os.MkdirTemp("", "wmpf-devtools-frontend-*")
	if err != nil {
		return "", err
	}
	logPath := profile + ".log"
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		_ = os.RemoveAll(profile)
		return "", err
	}
	cmd := exec.Command(browser,
		"--headless=new", "--disable-gpu", "--no-sandbox", "--disable-dev-shm-usage",
		"--no-first-run", "--no-default-browser-check",
		"--user-data-dir="+profile, "--remote-debugging-port=0", "about:blank")
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		logFile.Close()
		_ = os.RemoveAll(profile)
		_ = os.Remove(logPath)
		return "", err
	}
	_ = logFile.Close()
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	portFile := filepath.Join(profile, "DevToolsActivePort")
	var port string
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if !processAlive(exited) {
			break
		}
		if raw, rerr := os.ReadFile(portFile); rerr == nil {
			lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
			if len(lines) > 0 && strings.TrimSpace(lines[0]) != "" {
				port = strings.TrimSpace(lines[0])
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if port == "" {
		if processAlive(exited) {
			_ = cmd.Process.Kill()
			<-exited
		}
		_ = os.RemoveAll(profile)
		_ = os.Remove(logPath)
		return "", fmt.Errorf("DevTools 前端服务未就绪，日志：%s", logPath)
	}
	if err := verifyDevtoolsFrontend(port); err != nil {
		if processAlive(exited) {
			_ = cmd.Process.Kill()
			<-exited
		}
		_ = os.RemoveAll(profile)
		_ = os.Remove(logPath)
		return "", fmt.Errorf("DevTools 前端校验失败：%w", err)
	}
	f.cmd, f.exited, f.port, f.profile, f.logPath = cmd, exited, port, profile, logPath
	return port, nil
}

// ProxyFile forwards /devtools/* to the headless browser's bundled frontend.
func (f *devtoolsFrontend) ProxyFile(w http.ResponseWriter, r *http.Request, rest string) {
	port, err := f.Ensure()
	if err != nil {
		http.Error(w, "DevTools frontend unavailable: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	target := "http://127.0.0.1:" + port + "/devtools/" + rest
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target, nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	client := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}
	resp, err := client.Do(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for _, key := range []string{"Content-Type", "Cache-Control", "ETag", "Last-Modified", "Content-Length"} {
		if value := resp.Header.Get(key); value != "" {
			w.Header().Set(key, value)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(resp.Body, 64<<20))
}

func validLoopbackWS(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "ws" {
		return false
	}
	host := u.Hostname()
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

// ProxyCDP bridges a browser DevTools WebSocket to a session's debug bridge.
func (f *devtoolsFrontend) ProxyCDP(w http.ResponseWriter, r *http.Request, upstream string) {
	if !validLoopbackWS(upstream) {
		http.Error(w, "no CDP endpoint for this session", http.StatusNotFound)
		return
	}
	dialer := websocket.Dialer{
		Proxy:            nil,
		HandshakeTimeout: 5 * time.Second,
	}
	up, _, err := dialer.DialContext(r.Context(), upstream, nil)
	if err != nil {
		http.Error(w, "dialing CDP bridge: "+err.Error(), http.StatusBadGateway)
		return
	}
	upgrader := websocket.Upgrader{
		CheckOrigin: func(*http.Request) bool { return true },
	}
	client, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		up.Close()
		return
	}
	defer client.Close()
	defer up.Close()
	var once sync.Once
	closeBoth := func() {
		once.Do(func() {
			_ = client.Close()
			_ = up.Close()
		})
	}
	copyWS := func(dst, src *websocket.Conn) {
		for {
			kind, data, rerr := src.ReadMessage()
			if rerr != nil {
				closeBoth()
				return
			}
			if werr := dst.WriteMessage(kind, data); werr != nil {
				closeBoth()
				return
			}
		}
	}
	go copyWS(up, client)
	copyWS(client, up)
}

// devtoolsEndpointURL builds the browser URL for one session through the
// workbench origin, so only the workbench port needs to be reachable.
func devtoolsEndpointURL(origin, token, sessionID string) string {
	host := strings.TrimPrefix(strings.TrimPrefix(origin, "http://"), "https://")
	return origin + "/devtools/inspector.html?ws=" + host + "/cdp/" + token + "/" + url.PathEscape(sessionID) + "/browser"
}
