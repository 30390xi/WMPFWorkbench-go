package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"wmpf-lab/session/account"
	"wmpf-lab/session/profile"
)

//go:embed ui
var uiFiles embed.FS

type desktop struct {
	*workbench
	origin     string
	listenAddr string // actual TCP address the workbench+MCP HTTP server listens on
	public     bool   // bound beyond loopback: same-origin check uses the request Host
	uiKey      string
	mcpKey     string
	cdpToken   string
	frontend   *devtoolsFrontend
	stop       context.CancelFunc
}

// requestOrigin is the base URL the browser used to reach the workbench. When
// bound to 0.0.0.0 the saved origin is loopback, but a LAN client must receive
// its own reachable address in the connection config.
func (d *desktop) requestOrigin(r *http.Request) string {
	if d.public {
		return "http://" + r.Host
	}
	return d.origin
}

// serviceConfig exposes the current listen configuration read-only. The GUI
// and MCP HTTP server share one process and one listener, so bind/port cannot
// be changed hot without dropping the page that issued the request. The UI
// shows these values and offers safe hot operations (MCP switch, diagnostics,
// service status) instead of pretending to rebind a live socket.
func (d *desktop) serviceConfig() map[string]any {
	addr := d.listenAddr
	if addr == "" {
		// Fall back to the browser-facing origin when the listener address was
		// not recorded (e.g. tests constructing a desktop directly).
		if host, port, err := net.SplitHostPort(strings.TrimPrefix(d.origin, "http://")); err == nil {
			addr = net.JoinHostPort(host, port)
		}
	}
	bind, port := "", ""
	if host, p, err := net.SplitHostPort(addr); err == nil {
		bind, port = host, p
	}
	if bind == "" {
		bind = "127.0.0.1"
	}
	dumpPort := d.options.dumpPort
	if dumpPort < 1 || dumpPort > 65535 {
		dumpPort = 8788
	}
	return map[string]any{
		"listen_addr": addr,
		"mcp_bind":    bind,
		"mcp_port":    port,
		"login_port":  dumpPort,
		"target_port": d.options.targetPort,
		"cdp_port":    d.options.cdpPort,
		"mcp_enabled": d.mcpEnabled(),
		"public":      d.public,
		"mcp_url":     d.origin + "/mcp",
	}
}

// serviceStatus reports live, non-destructive health of the workbench process.
// It deliberately does not start/stop the listener: the GUI is served by the
// same process, so a "stop" would sever the very connection asking for it.
func (d *desktop) serviceStatus() map[string]any {
	d.mu.Lock()
	toolCount := len(d.tools)
	d.mu.Unlock()
	cfg := d.serviceConfig()
	env := d.environment()
	runtimeReady := false
	if d.workbench.runtime != nil {
		runtimeReady = true
	}
	return map[string]any{
		"workbench": "running",
		"mcp":       map[string]any{"enabled": d.mcpEnabled(), "url": cfg["mcp_url"], "tools": toolCount},
		"listen":    cfg,
		"runtime":   map[string]any{"loaded": runtimeReady, "present": env["runtime_present"]},
		"login_service": map[string]any{
			"mode": "native",
			"port": cfg["login_port"],
		},
		"checked_at": time.Now().Format(time.RFC3339),
	}
}

// environment reports local prerequisites so the Web UI can explain why a
// capability is or is not usable instead of surfacing opaque failures.
func (d *desktop) environment() map[string]any {
	profileDir, _ := profile.Dir()
	storeDir := d.options.store
	if storeDir == "" {
		storeDir = account.DefaultStoreDir()
	}
	runtimeDir := d.options.runtimeDir
	runtimePresent := false
	if runtimeDir != "" {
		if info, err := os.Stat(filepath.Join(runtimeDir, "runtime")); err == nil && info.IsDir() {
			runtimePresent = true
		}
	}
	_, xvfbErr := exec.LookPath("Xvfb")
	display := d.options.display
	displaySource := "none"
	if display != "" {
		displaySource = "configured"
		if strings.HasPrefix(display, ":") && os.Getenv("DISPLAY") == "" {
			displaySource = "xvfb"
		}
	} else if os.Getenv("WAYLAND_DISPLAY") != "" {
		displaySource = "wayland"
	} else if os.Getenv("DISPLAY") != "" {
		displaySource = "displayserver"
		display = os.Getenv("DISPLAY")
	}
	return map[string]any{
		"platform":        "linux",
		"host_configured": d.options.host != "",
		"host_path":       d.options.host,
		"debug":           d.options.debug,
		"display":         display,
		"display_source":  displaySource,
		"env_display":     os.Getenv("DISPLAY"),
		"wayland_display": os.Getenv("WAYLAND_DISPLAY"),
		"xvfb_available":  xvfbErr == nil,
		"runtime_dir":     runtimeDir,
		"runtime_present": runtimePresent,
		"profile_dir":     profileDir,
		"work_dir":        d.options.work,
		"root_dir":        d.options.root,
		"store_dir":       storeDir,
		"project_dir":     d.options.project,
		"netlog_dir":      d.options.netlogDir,
		"login_backend":   "sidecar",
		"service":         d.serviceConfig(),
	}
}

func (d *desktop) serveAPI(w http.ResponseWriter, r *http.Request) {
	var result any
	var err error
	name := r.PathValue("action")
	switch name {
	case "overview":
		if err = d.reload(); err != nil {
			break
		}
		type entry struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Schema      json.RawMessage `json:"schema"`
			Enabled     bool            `json:"enabled"`
		}
		d.mu.Lock()
		tools := make([]entry, 0, len(d.tools))
		for _, t := range d.tools {
			tools = append(tools, entry{t.Name, t.Description, json.RawMessage(t.Schema), !slices.Contains(d.disabled, t.Name)})
		}
		logs := slices.Clone(d.log)
		d.mu.Unlock()
		result = map[string]any{"tools": tools, "log": logs, "url": d.requestOrigin(r) + "/mcp", "mcp_enabled": d.mcpEnabled()}
	case "environment":
		result = d.environment()
	case "service-status":
		// Non-destructive diagnosis of the current process. Never starts/stops
		// the listener (that would kill the page issuing the request).
		result = d.serviceStatus()
	case "mcp-enabled":
		var args struct {
			Enabled *bool `json:"enabled"`
		}
		if err = json.NewDecoder(r.Body).Decode(&args); err == nil {
			if args.Enabled != nil {
				err = d.setMCPEnabled(*args.Enabled)
				if err == nil {
					state := "开启"
					if !*args.Enabled {
						state = "关闭"
					}
					d.record("GUI", "mcp-enabled", "ok", "MCP 总开关已"+state)
				} else {
					d.record("GUI", "mcp-enabled", "error", "设置 MCP 总开关失败："+maskLogText(err.Error(), nil))
				}
			}
		}
		result = map[string]any{"enabled": d.mcpEnabled(), "saved": err == nil}
	case "search-capabilities":
		if d.searchCaps != nil {
			result = d.searchCaps()
		} else {
			result = map[string]any{"wechat": false, "sources": []map[string]any{
				{"value": "yyb", "label": "应用宝", "available": true},
				{"value": "offline", "label": "离线", "available": true},
			}}
		}
	case "settings":
		var args struct {
			Disabled []string `json:"disabled"`
		}
		if err = json.NewDecoder(r.Body).Decode(&args); err == nil {
			err = d.setDisabled(args.Disabled)
			if err == nil {
				message := fmt.Sprintf("工具设置已保存：已启用 %d 个，停用 %d 个", len(d.tools)-len(args.Disabled), len(args.Disabled))
				if n := len(args.Disabled); n > 0 && n <= 3 {
					message += "（停用：" + strings.Join(args.Disabled, "、") + "）"
				}
				d.record("GUI", "settings", "ok", message)
			} else {
				d.record("GUI", "settings", "error", "保存工具设置失败："+maskLogText(err.Error(), nil))
			}
		}
		result = map[string]bool{"saved": err == nil}
	case "clear-log":
		d.mu.Lock()
		d.log = nil
		d.mu.Unlock()
		result = map[string]bool{"cleared": true}
	case "http-config":
		result = config(map[string]any{"type": "http", "url": d.requestOrigin(r) + "/mcp", "headers": map[string]string{"Authorization": "Bearer " + d.mcpKey}})
		d.record("GUI", "config", "ok", "读取 HTTP MCP 配置")
	case "stdio-config":
		result, err = d.stdioConfig()
		if err == nil {
			d.record("GUI", "config", "ok", "读取 stdio MCP 配置")
		} else {
			d.record("GUI", "config", "error", "读取 stdio MCP 配置失败："+maskLogText(err.Error(), nil))
		}
	case "image":
		var args struct {
			Path string `json:"path"`
		}
		if err = json.NewDecoder(r.Body).Decode(&args); err == nil {
			result, err = d.imageDataURL(args.Path)
		}
	case "quit":
		d.record("GUI", "workbench", "ok", "退出工作台")
		d.stop()
		result = map[string]bool{"stopping": true}
	default:
		for _, t := range d.tools {
			if t.Name != name {
				continue
			}
			var args json.RawMessage
			if err = json.NewDecoder(r.Body).Decode(&args); err == nil {
				result, err = d.invoke(r.Context(), t, args, "GUI")
				if err == nil {
					result = d.augmentSessionURLs(r, result)
				}
			}
			break
		}
		if result == nil && err == nil {
			err = fmt.Errorf("工具 %q 未加载", name)
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		result = map[string]string{"error": err.Error()}
	}
	_ = json.NewEncoder(w).Encode(result)
}

// imageDataURL returns a private applet screenshot as a data URL so the web UI
// can display captures larger than the MCP inline limit directly.
func (d *desktop) imageDataURL(rawPath string) (any, error) {
	path := strings.TrimSpace(rawPath)
	if path == "" {
		return nil, errors.New("path is required")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	base := filepath.Base(abs)
	ext := strings.ToLower(filepath.Ext(base))
	mime := ""
	switch ext {
	case ".jpg", ".jpeg":
		mime = "image/jpeg"
	case ".png":
		mime = "image/png"
	default:
		return nil, errors.New("unsupported image type")
	}
	if !strings.HasPrefix(base, "applet-") {
		return nil, errors.New("only applet screenshots can be read")
	}
	work := filepath.Clean(d.options.work)
	if work == "" || work == "." {
		return nil, errors.New("work directory is not configured")
	}
	parent := filepath.Dir(work)
	workBase := filepath.Base(work)
	rel, err := filepath.Rel(parent, abs)
	if err != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return nil, errors.New("file is outside the work directory")
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 2 || (parts[0] != workBase && !strings.HasPrefix(parts[0], workBase+"-")) {
		return nil, errors.New("file is outside the work directory")
	}
	st, err := os.Lstat(abs)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	if st.Size() > 16<<20 {
		return nil, errors.New("image is too large")
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"data_url": "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data),
		"bytes":    len(data),
		"path":     abs,
	}, nil
}

// augmentSessionURLs adds browser-reachable DevTools URLs to runtime status and
// launch results whenever they carry a sessions list.
func (d *desktop) augmentSessionURLs(r *http.Request, result any) any {
	if result == nil {
		return result
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return result
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil {
		return result
	}
	rowsAny, ok := obj["sessions"]
	if !ok {
		return result
	}
	rows, ok := rowsAny.([]any)
	if !ok || len(rows) == 0 {
		return result
	}
	origin := d.requestOrigin(r)
	var frontendErr error
	if d.frontend != nil {
		_, frontendErr = d.frontend.Ensure()
	}
	for _, rowAny := range rows {
		row, ok := rowAny.(map[string]any)
		if !ok {
			continue
		}
		sid, _ := row["session_id"].(string)
		if sid == "" {
			continue
		}
		if frontendErr != nil {
			row["devtools_error"] = frontendErr.Error()
			continue
		}
		row["devtools_url"] = devtoolsEndpointURL(origin, d.cdpToken, sid)
	}
	return obj
}

func config(server map[string]any) map[string]any {
	return map[string]any{"mcpServers": map[string]any{"wmpf": server}}
}

func (d *desktop) stdioConfig() (any, error) {
	path, err := os.Executable()
	if err != nil {
		return nil, err
	}
	dir, err := profile.Dir()
	if err != nil {
		return nil, err
	}
	args := []string{}
	for _, item := range []struct{ flag, path string }{{"-root", d.options.root}, {"-work", d.options.work}, {"-store", d.options.store}} {
		if item.path == "" {
			continue
		}
		absolute, err := filepath.Abs(item.path)
		if err != nil {
			return nil, err
		}
		args = append(args, item.flag, absolute)
	}
	return config(map[string]any{"command": path, "args": args, "env": map[string]string{profile.Env: dir}}), nil
}

func (d *desktop) handler() http.Handler {
	assets, _ := fs.Sub(uiFiles, "ui")
	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServerFS(assets))
	mux.HandleFunc("GET /devtools/{rest...}", func(w http.ResponseWriter, r *http.Request) {
		if d.frontend == nil {
			http.Error(w, "devtools frontend unavailable", http.StatusServiceUnavailable)
			return
		}
		d.frontend.ProxyFile(w, r, r.PathValue("rest"))
	})
	mux.HandleFunc("GET /cdp/{token}/{session}/browser", func(w http.ResponseWriter, r *http.Request) {
		if d.cdpToken == "" || subtle.ConstantTimeCompare([]byte(r.PathValue("token")), []byte(d.cdpToken)) != 1 {
			http.Error(w, "invalid devtools token", http.StatusForbidden)
			return
		}
		ws := ""
		if provider, ok := d.workbench.runtime.(interface{ SessionWebsocket(string) string }); ok {
			ws = provider.SessionWebsocket(r.PathValue("session"))
		}
		if ws == "" {
			http.Error(w, "session is not running", http.StatusNotFound)
			return
		}
		if d.frontend == nil {
			http.Error(w, "devtools bridge unavailable", http.StatusServiceUnavailable)
			return
		}
		d.frontend.ProxyCDP(w, r, ws)
	})
	mux.HandleFunc("GET /instance/{nonce}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Wmpf-Instance", instanceProof(d.uiKey, r.PathValue("nonce")))
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /api/diagnostics-zip", d.serveDiagnosticsZip)
	mux.HandleFunc("POST /api/{action}", d.serveAPI)
	stream := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return d.Server }, nil)
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
		mux.Handle(method+" /mcp", stream)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyAsset := strings.HasPrefix(r.URL.Path, "/devtools/") || strings.HasPrefix(r.URL.Path, "/cdp/")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if !proxyAsset {
			w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; connect-src 'self' ws: wss:; style-src 'self' 'unsafe-inline'; object-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		}
		origin := r.Header.Get("Origin")
		if d.public {
			if origin != "" && origin != "http://"+r.Host {
				http.Error(w, "cross-origin requests are not allowed", http.StatusForbidden)
				return
			}
		} else if "http://"+r.Host != d.origin || (origin != "" && origin != d.origin) {
			http.Error(w, "local requests only", http.StatusForbidden)
			return
		}
		if r.URL.Path == "/mcp" || r.Method != "GET" {
			key := d.uiKey
			if r.URL.Path == "/mcp" {
				key = d.mcpKey
			}
			if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+key)) != 1 {
				http.Error(w, "workbench access required", http.StatusUnauthorized)
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

func instanceProof(key, nonce string) string {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(nonce))
	return fmt.Sprintf("%x", mac.Sum(nil))
}

// loadOrCreateKey keeps the workbench and MCP access keys stable across
// restarts. The file lives in the private profile directory with 0600 mode.
func loadOrCreateKey(dir, name string) (string, error) {
	path := filepath.Join(dir, name)
	if raw, err := os.ReadFile(path); err == nil {
		if key := strings.TrimSpace(string(raw)); len(key) >= 16 && !strings.ContainsAny(key, "\r\n\t ") {
			return key, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	key := rand.Text()
	if err := writeLocal(path, []byte(key+"\n")); err != nil {
		return "", err
	}
	_ = os.Chmod(path, 0o600)
	return key, nil
}

// Don't send a saved access key to a different process reusing this port.
func existingGUI(ctx context.Context, origin, path string) (string, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	link := strings.TrimSpace(string(raw))
	key, ok := strings.CutPrefix(link, origin+"/#")
	if !ok || key == "" {
		return "", false
	}
	nonce := rand.Text()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/instance/"+nonce, nil)
	if err != nil {
		return "", false
	}
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	return link, resp.StatusCode == http.StatusNoContent && resp.Header.Get("Wmpf-Instance") == instanceProof(key, nonce)
}

func openGUI(ctx context.Context, link string) error {
	return exec.CommandContext(ctx, "xdg-open", link).Run()
}

func (b *workbench) serveGUI(ctx context.Context, addr string, open bool) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("workbench address must be HOST:PORT: %w", err)
	}
	if n, perr := strconv.Atoi(port); perr != nil || n < 1 || n > 65535 {
		return fmt.Errorf("workbench port must be between 1 and 65535: %q", port)
	}
	if host == "localhost" {
		host = "127.0.0.1"
		addr = net.JoinHostPort(host, port)
	}
	public := !loopback(addr) && host != ""
	displayHost := host
	if displayHost == "" || displayHost == "0.0.0.0" || displayHost == "::" {
		displayHost = "127.0.0.1"
		public = true
	}
	origin := "http://" + net.JoinHostPort(displayHost, port)
	open = open && (os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != "")
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			path := filepath.Join(b.options.work, "workbench-"+port+".url")
			if link, ok := existingGUI(ctx, origin, path); ok {
				if open {
					return openGUI(ctx, link)
				}
				fmt.Fprintln(os.Stderr, "WMPF GUI already running, private URL file", path)
				return nil
			}
		}
		return err
	}
	defer ln.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	uiKey, mcpKey := rand.Text(), rand.Text()
	if dir, perr := profile.Dir(); perr == nil {
		if key, kerr := loadOrCreateKey(dir, "workbench-ui.key"); kerr == nil {
			uiKey = key
		} else {
			fmt.Fprintln(os.Stderr, "wmpf-mcp: saving workbench access key:", kerr)
		}
		if key, kerr := loadOrCreateKey(dir, "workbench-mcp.key"); kerr == nil {
			mcpKey = key
		} else {
			fmt.Fprintln(os.Stderr, "wmpf-mcp: saving workbench MCP key:", kerr)
		}
	}
	d := desktop{workbench: b, origin: origin, listenAddr: addr, public: public, uiKey: uiKey, mcpKey: mcpKey, cdpToken: rand.Text(), frontend: &devtoolsFrontend{}, stop: cancel}
	defer d.frontend.Stop()
	go func() {
		if _, ferr := d.frontend.Ensure(); ferr != nil {
			fmt.Fprintln(os.Stderr, "wmpf-mcp: devtools frontend:", ferr)
		}
	}()
	link := d.origin + "/#" + d.uiKey
	path := filepath.Join(b.options.work, fmt.Sprintf("workbench-%d.url", ln.Addr().(*net.TCPAddr).Port))
	if err := writeLocal(path, []byte(link+"\n")); err != nil {
		return err
	}
	defer os.Remove(path)
	d.record("系统", "workbench", "ok", "工作台已启动，监听 "+addr)
	fmt.Fprintf(os.Stderr, "WMPF GUI %s  private URL file %s\n", d.origin, path)
	if d.public {
		fmt.Fprintf(os.Stderr, "wmpf-mcp: workbench is reachable from the network on %s; remote clients must use the private URL key (replace 127.0.0.1 with this host's address)\n", ln.Addr())
	}
	srv := http.Server{Handler: http.MaxBytesHandler(d.handler(), 1<<20), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 90 * time.Second}
	if open {
		go func() {
			if err := openGUI(ctx, link); err != nil && ctx.Err() == nil {
				fmt.Fprintln(os.Stderr, "xdg-open failed, open the private URL file manually")
			}
		}()
	}
	stopped := make(chan error, 1)
	go func() {
		<-ctx.Done()
		stopCtx, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		stopped <- srv.Shutdown(stopCtx)
	}()
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return <-stopped
}
