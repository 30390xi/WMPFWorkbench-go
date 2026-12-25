// wmpf-mcp serves login and catalog tools on stdio or loopback HTTP.
// With -host it also serves the standalone runtime tools.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"wmpf-lab/session"
	"wmpf-lab/session/account"
	"wmpf-lab/session/bundle"
	"wmpf-lab/session/catalog"
	"wmpf-lab/session/dumpclient"
	"wmpf-lab/session/export"
	"wmpf-lab/session/login"
	"wmpf-lab/session/mcpserver"
	"wmpf-lab/session/profile"
	"wmpf-lab/session/runtime"
	"wmpf-lab/session/scan"
	"wmpf-lab/session/source"
	"wmpf-lab/session/toolkit"
)

func main() {
	var hostArgs session.FlagList
	var (
		host          = flag.String("host", "", "wmpfhost executable (default: the embedded runtime released under the profile; pass -host \"\" for login and catalog only)")
		root          = flag.String("root", "", "wmpf_root_dir of the runtime (default ~/.wmpf-lab/root)")
		runtimeDir    = flag.String("runtime", "/opt/wechat/RadiumWMPF", "directory that holds runtime/, the library appends /runtime itself")
		work          = flag.String("work", "", "directory for commands, launch inputs and logs (default ~/.wmpf-lab/work)")
		project       = flag.String("project", "", "project directory for privacy reports, app.json routes and local .wxapkg build exports (default <work>/project)")
		netlogDir     = flag.String("netlog-dir", "", "dedicated Chromium NetLog directory for offline summaries (default <work>/netlog)")
		display       = flag.String("display", "", "DISPLAY for the host and its runtime")
		xvfb          = flag.Bool("xvfb", true, "when DISPLAY/WAYLAND_DISPLAY are empty and the runtime is enabled, start Xvfb automatically if installed (use -xvfb=false to disable)")
		noHTTPProxy   = flag.Bool("host-no-http-proxy", false, "omit HTTP_PROXY and HTTPS_PROXY from the host environment only")
		debug         = flag.Bool("debug", true, "enable the debug bridge and dynamic tools by default (use -debug=false to disable)")
		debugLib      = flag.String("debug-lib", "", "debug library (implies -debug; with -debug the default is libwmpf_debug.so beside -host)")
		jumpLib       = flag.String("jump-lib", "", "LD_PRELOAD helper rewriting JsApiNavigateToMiniProgram AppID for two-hop (default: WMPF_JUMP_LIB, libwmpf_jump.so beside -host, build/libwmpf_jump.so)")
		bridgeAppID   = flag.String("bridge-appid", "", "listed bridge mini program appid for unlisted two-hop (default wx1644df8e4fe6f725)")
		productID     = flag.Int("product-id", 3000, "product id passed to the host")
		clientVersion = flag.Uint64("client-version", 1661404927, "client version passed to the host")
		targetPort    = flag.Int("target-port", 9421, "port the runtime's browser process dials")
		cdpPort       = flag.Int("cdp-port", 62000, "port CDP clients connect to")
		listenHTTP    = flag.String("listen-http", "", "serve HTTP on HOST:PORT instead of stdio; with -gui the default is 127.0.0.1:18767 (use 0.0.0.0:PORT for LAN access)")
		listenPublic  = flag.Bool("listen-public", false, "allow non-GUI -listen-http on a non-loopback address (serves MCP and /api/login to the network)")
		gui           = flag.Bool("gui", false, "open the local workbench (default 127.0.0.1:18767; runtime and debug tools load by default)")
		noOpen        = flag.Bool("no-open", false, "save the private workbench URL without opening a browser")
		autoLogin     = flag.Bool("auto-login", false, "call AutoLogin to reuse a logged-in -root without re-scanning")
		store         = flag.String("store", "", "wxapkg-dump account directory containing account.json")
		dumpPort      = flag.Int("dump-port", 8788, "wxapkg-dump sidecar loopback port")
		wxDump        = flag.String("wx-dump", "", "wxapkg-dump/wx-dump sidecar executable")
		wxSearch      = flag.String("wx-search", "", "wx-search sidecar executable (default: discover via WMPF_WX_SEARCH, bin dirs or PATH)")
		accountID     = flag.String("account", "", "require this identity/openid to be selected in wx-dump")
		repo          = flag.String("repo", "", "repository root containing wxapkg/ (default: discover from WMPF_REPO_DIR, the executable or cwd)")
		loginBackend  = flag.String("login-backend", "sidecar", "account backend: sidecar (wx-dump)")
	)
	flag.Var(&hostArgs, "host-arg", "argument passed to the host before its standard flags; repeatable")
	flag.Parse()
	if *loginBackend != "sidecar" {
		fmt.Fprintln(os.Stderr, "wmpf-mcp: only -login-backend=sidecar is supported; remove the old backend flag")
		os.Exit(2)
	}
	hostSet := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "host" {
			hostSet = true
		}
	})
	var embedded map[string]string
	if profileDir, derr := profile.Dir(); derr == nil {
		paths, berr := bundle.Install(profileDir)
		if berr != nil {
			fmt.Fprintln(os.Stderr, "wmpf-mcp: releasing embedded helpers:", berr)
		} else {
			embedded = paths
		}
	}
	if !hostSet && embedded[bundle.Host] != "" {
		*host = embedded[bundle.Host]
	}
	stopXvfb := func() {}
	if *xvfb && *host != "" && *display == "" && os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		if name, stop, xerr := startXvfb(); xerr == nil {
			*display = name
			stopXvfb = stop
			fmt.Fprintf(os.Stderr, "wmpf-mcp: no DISPLAY found, started Xvfb on %s (headless virtual display)\n", name)
		} else if !errors.Is(xerr, errXvfbNotFound) {
			fmt.Fprintln(os.Stderr, "wmpf-mcp: starting Xvfb:", xerr)
		}
	}
	defer stopXvfb()
	options, err := resolve(mcpOptions{
		host: *host, hostArgs: hostArgs, root: *root, work: *work, autoLogin: *autoLogin,
		project: *project, netlogDir: *netlogDir, store: *store, dumpPort: *dumpPort, wxDump: *wxDump,
		wxSearch: *wxSearch, accountID: *accountID, repo: *repo,
		runtimeDir: *runtimeDir, display: *display, debug: *debug,
		targetPort: *targetPort, cdpPort: *cdpPort,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "wmpf-mcp:", err)
		os.Exit(1)
	}
	if *gui && *listenHTTP == "" {
		*listenHTTP = "127.0.0.1:18767"
	}
	if !*gui && *listenHTTP != "" && !loopback(*listenHTTP) && !*listenPublic {
		fmt.Fprintln(os.Stderr, "wmpf-mcp: -listen-http requires a loopback address, e.g. 127.0.0.1:8080 (add -listen-public to bind a network address)")
		os.Exit(1)
	}
	storeDir := options.store
	if storeDir == "" {
		storeDir = account.DefaultStoreDir()
	}
	port := options.dumpPort
	if port < 1 || port > 65535 {
		port = 8788
	}
	dumpCli := dumpclient.New(dumpclient.Options{
		BaseURL:    fmt.Sprintf("http://127.0.0.1:%d", port),
		ExePath:    options.wxDump,
		Workspace:  filepath.Join(options.work, "dump-workspace"),
		RemoteHome: storeDir,
		AutoStart:  true,
	})
	var current mcpserver.Runtime
	var pool *runtime.Pool
	if options.host != "" {
		pool = runtime.NewPool(runtime.Config{
			Host: session.Config{
				HostCommand:   append([]string{options.host}, options.hostArgs...),
				RootDir:       options.root,
				RuntimeDir:    *runtimeDir,
				ProductID:     *productID,
				ClientVersion: *clientVersion,
				WorkDir:       options.work,
				Display:       *display,
				NoHTTPProxy:   *noHTTPProxy,
				DebugLib:      *debugLib,
			},
			Debug:         *debug,
			AutoLogin:     options.autoLogin,
			AccountStore:  options.hostStore(),
			Dump:          dumpCli,
			AccountID:     *accountID,
			TargetAddr:    fmt.Sprintf("127.0.0.1:%d", *targetPort),
			CDPAddr:       fmt.Sprintf("127.0.0.1:%d", *cdpPort),
			BridgeAppID:   *bridgeAppID,
			JumpLib:       *jumpLib,
			DebugStateDir: filepath.Join(options.work, "debug"),
		})
		current = pool
	}
	server, err := newServer(options, current)
	// Keep the optional search credential out of the native host and its children.
	os.Unsetenv("WMPF_DATAXAPI_KEY")
	if err != nil {
		fmt.Fprintln(os.Stderr, "wmpf-mcp:", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *gui {
		err = server.serveGUI(ctx, *listenHTTP, !*noOpen)
	} else {
		var apiHandler http.Handler
		if api := newLoginAPI(server); api != nil {
			apiHandler = api.handler()
		}
		err = serve(ctx, server.Server, *listenHTTP, apiHandler, *listenPublic)
	}
	if server.stopExports != nil {
		server.stopExports()
	}
	if server.stopSource != nil {
		server.stopSource()
	}
	if server.stopRemoteExport != nil {
		server.stopRemoteExport()
	}
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		err = nil
	}
	if current != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		err = errors.Join(err, current.Shutdown(shutdownCtx))
		cancel()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "wmpf-mcp:", err)
		os.Exit(1)
	}
}

func loopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	return err == nil && (host == "localhost" || net.ParseIP(host).IsLoopback())
}

func fileExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// locateRepoDir finds the checkout root that holds wxapkg/killwxapkg (the Go
// offline worker source). Explicit -repo wins, then WMPF_REPO_DIR, then parents
// of the executable and cwd. An absent checkout does not block startup.
func locateRepoDir(explicit string) string {
	if strings.TrimSpace(explicit) != "" {
		return explicit
	}
	starts := []string{}
	if env := strings.TrimSpace(os.Getenv("WMPF_REPO_DIR")); env != "" {
		starts = append(starts, env)
	}
	if exe, err := os.Executable(); err == nil {
		starts = append(starts, filepath.Dir(exe))
	}
	if wd, err := os.Getwd(); err == nil {
		starts = append(starts, wd)
	}
	for _, start := range starts {
		dir := start
		for range 10 {
			if fileExists(filepath.Join(dir, "wxapkg", "killwxapkg", "cmd", "offline", "main.go")) ||
				fileExists(filepath.Join(dir, "build", "wxapkg-offline")) {
				return dir
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	return ""
}

func newServer(options mcpOptions, current mcpserver.Runtime) (*workbench, error) {
	storeDir := options.store
	if storeDir == "" {
		storeDir = account.DefaultStoreDir()
	}
	port := options.dumpPort
	if port < 1 || port > 65535 {
		port = 8788
	}
	dumpCli := dumpclient.New(dumpclient.Options{
		BaseURL:    fmt.Sprintf("http://127.0.0.1:%d", port),
		ExePath:    options.wxDump,
		Workspace:  filepath.Join(options.work, "dump-workspace"),
		RemoteHome: storeDir,
		AutoStart:  true,
	})
	sessionProvider := catalog.ServiceSessionProvider(dumpCli)
	runtimeRoots := []string{options.root}
	selectedAccount := func(ctx context.Context) *dumpclient.AccountView {
		st, err := dumpCli.Status(ctx)
		if err != nil {
			ensureCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			if ensureErr := dumpCli.Ensure(ensureCtx); ensureErr == nil {
				st, err = dumpCli.Status(ensureCtx)
			}
			cancel()
		}
		if err != nil || st.Account == nil || !st.Account.Online {
			return nil
		}
		return st.Account
	}
	if !options.hostLoginDisabled && storeDir != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		acct := selectedAccount(ctx)
		cancel()
		if acct != nil {
			if scope := account.ProfileScopeFor(acct.Provider, acct.Ref()); scope != "" {
				scoped := runtime.ScopedProfilePath(options.root, scope)
				if scoped != options.root {
					runtimeRoots = append(runtimeRoots, scoped)
				}
			}
		}
	}
	// Concurrent sessions use deterministic slot roots; index and decrypt all
	// of them up front so packages downloaded by any session are visible.
	baseRoots := append([]string(nil), runtimeRoots...)
	for slot := 1; slot < runtime.MaxConcurrentSessions; slot++ {
		for _, baseRoot := range baseRoots {
			runtimeRoots = append(runtimeRoots, runtime.SlotProfilePath(baseRoot, slot))
		}
	}
	catalogRoots := make([]catalog.Root, 0, len(runtimeRoots))
	for i, rootDir := range runtimeRoots {
		label := "profile"
		if i > 0 {
			label = fmt.Sprintf("profile-%d", i+1)
		}
		catalogRoots = append(catalogRoots, catalog.Root{Label: label, Path: rootDir})
	}
	deps := catalog.Deps{
		SearchScope: dumpCli.SearchScope,
		Roots:       catalogRoots,
		WorkDir:     options.work,
		Session:     sessionProvider,
	}
	if key := os.Getenv("WMPF_DATAXAPI_KEY"); key != "" {
		deps.AppletSearcher = catalog.DataXSearcher(key)
	}
	// Local Go login and credential-file fallback are not account backends.
	if deps.AppletSearcher == nil {
		exe := options.wxSearch
		if exe == "" {
			dataDir := storeDir
			if dir, perr := profile.Dir(); perr == nil && dir != "" {
				dataDir = dir
			}
			exe = catalog.LocateWXSearch(dataDir)
			if exe == "" && dataDir != storeDir {
				exe = catalog.LocateWXSearch(storeDir)
			}
		}
		searcher := catalog.NewWXSearchSearcher(exe, storeDir)
		searcher.ServiceURL = dumpCli.BaseURL()
		deps.AppletSearcher = searcher
	}
	if current != nil {
		deps.ActiveAppID = func(ctx context.Context, sessionID string) string {
			active := current.Status(ctx).AppID
			if sessionID != "" && sessionID != active {
				return ""
			}
			return active
		}
	}
	service := catalog.NewService(deps)
	resolveName := func(ctx context.Context, name string) (string, error) {
		if options.hostLoginDisabled {
			return service.Local.ResolveLaunchName(ctx, name)
		}
		if selectedAccount(ctx) == nil {
			return service.Local.ResolveLaunchName(ctx, name)
		}
		return service.ResolveLaunchName(ctx, name)
	}
	server := &workbench{options: options, runtime: current, mcpOn: true}
	server.searchCaps = service.SearchCapabilities
	add := toolkit.Func(func(tool toolkit.Tool) { server.tools = append(server.tools, tool) })
	server.Server = mcpserver.New(current, resolveName, add)
	repoDir := locateRepoDir(options.repo)
	sourceSvc, err := source.Register(add, source.Config{
		Roots:     runtimeRoots,
		OutDir:    options.work,
		StateDir:  filepath.Join(options.work, "source"),
		RepoDir:   repoDir,
		ExportDir: filepath.Join(options.work, "wxapkg-export"),
		ActiveAppID: func(sessionID string) string {
			if current == nil {
				return ""
			}
			active := current.Status(context.Background()).AppID
			if sessionID != "" && sessionID != active {
				return ""
			}
			return active
		},
		IndexLookup: func(appid string) any {
			row, err := service.Local.Get(context.Background(), appid)
			if err != nil {
				return nil
			}
			return row
		},
	})
	if err != nil {
		return nil, err
	}
	server.stopSource = sourceSvc.Close
	service.UnpackedDir = sourceSvc.NewestUnpackedDir
	login.Register(add, login.Deps{Dump: dumpCli, AccountStore: storeDir})
	exportManager := export.New(dumpCli)
	server.stopRemoteExport = exportManager.Close
	profileDir, _ := profile.Dir()
	var decryptStatus func(id string) map[string]any
	if sourceSvc != nil {
		decryptStatus = func(id string) map[string]any {
			raw, merr := json.Marshal(sourceSvc.Status(id))
			if merr != nil {
				return nil
			}
			var job map[string]any
			if json.Unmarshal(raw, &job) != nil || job == nil {
				return nil
			}
			if job["task_id"] == nil && job["state"] == nil {
				return nil
			}
			return job
		}
	}
	export.Register(add, export.ToolConfig{
		Manager:    exportManager,
		Client:     dumpCli,
		DefaultDir: filepath.Join(options.work, "wxapkg-export"),
		Guard: export.PathGuard{
			Exact:         []string{repoDir, profileDir, options.root, options.work, filepath.Join(options.work, "source")},
			NoWriteInside: []string{repoDir, options.root, filepath.Join(options.work, "source")},
		},
		ActiveAppID: func(ctx context.Context, sessionID string) string {
			if current == nil {
				return ""
			}
			active := current.Status(ctx).AppID
			if sessionID != "" && sessionID != active {
				return ""
			}
			return active
		},
		DecryptStatus: decryptStatus,
	})
	if options.netlogDir != "" {
		tool, err := netLogTool(options.netlogDir)
		if err != nil {
			return nil, err
		}
		add.Add(tool)
	}
	if options.project != "" {
		checkSession := func(ctx context.Context, root *os.Root, id string) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if current == nil || !catalog.ValidAppID(id) {
				return errors.New("no matching active applet")
			}
			if s := current.Status(ctx); !s.Started || s.AppID != id {
				return errors.New("no matching active applet")
			}
			matched, err := catalog.ProjectMatches(root, id)
			if err != nil {
				return err
			}
			if !matched {
				return errors.New("project.config.json appid does not match session_id")
			}
			return nil
		}
		if options.projectExplicit {
			if err := scan.RegisterProject(add, options.project, options.work, checkSession); err != nil {
				return nil, fmt.Errorf("configuring project privacy checks: %w", err)
			}
		} else {
			scanActiveAppID := func(sessionID string) string {
				if current == nil {
					return ""
				}
				active := current.Status(context.Background()).AppID
				if sessionID != "" && sessionID != active {
					return ""
				}
				return active
			}
			if _, err := scan.Register(add, scan.Config{
				StateDir:    filepath.Join(options.work, "privacy"),
				ActiveAppID: scanActiveAppID,
				Source:      sourceSvc,
			}); err != nil {
				return nil, fmt.Errorf("configuring active-applet privacy checks: %w", err)
			}
		}
		debugActive := false
		if d, ok := current.(interface{ DebugEnabled() bool }); ok {
			debugActive = d.DebugEnabled()
		}
		if !debugActive {
			add.Add(catalog.ProjectRoutes(options.project, checkSession))
		}
		var open catalog.ProjectLauncher
		if p, ok := current.(*runtime.Pool); ok && !p.DebugEnabled() {
			open = p.OpenProject
		}
		server.stopExports = catalog.RegisterProjectExports(add, options.project, service.Local, open)
	}
	for _, tool := range service.Tools() {
		add.Add(tool)
	}
	add.Add(service.ResolveTool())
	if p, ok := current.(*runtime.Pool); ok {
		p.BindCatalog(service.Local)
		for _, tool := range p.NativeTools(options.project) {
			add.Add(tool)
		}
	}
	if err := server.loadSettings(); err != nil {
		return nil, err
	}
	return server, nil
}

func (o mcpOptions) hostStore() string {
	if o.hostLoginDisabled {
		return ""
	}
	return o.store
}

// mcpOptions are the flags that decide where the run keeps its files.
type mcpOptions struct {
	hostLoginDisabled bool

	host            string
	hostArgs        []string
	root, work      string
	project         string
	projectExplicit bool
	netlogDir       string
	autoLogin       bool
	store           string
	accountID       string
	dumpPort        int
	wxDump          string
	wxSearch        string
	repo            string
	runtimeDir      string
	display         string
	debug           bool
	targetPort      int
	cdpPort         int
}

// resolve applies the profile defaults: root/, work/, project/ and netlog/
// below the profile directory, and the wx-dump account directory. A value that was given wins. The default project and NetLog
// directories are created so their tools are always available without extra
// startup flags.
func resolve(options mcpOptions) (mcpOptions, error) {
	disabled, err := session.HostLoginDisabled(options.autoLogin, options.accountID, options.hostArgs)
	if err != nil {
		return options, err
	}
	options.projectExplicit = strings.TrimSpace(options.project) != ""
	if options.root == "" {
		if options.root, err = profile.DirPath("root"); err != nil {
			return options, err
		}
	}
	if options.work == "" {
		if options.work, err = profile.DirPath("work"); err != nil {
			return options, err
		}
	}
	if options.project == "" {
		options.project = filepath.Join(options.work, "project")
		if err := os.MkdirAll(options.project, 0o700); err != nil {
			return options, err
		}
	}
	if options.netlogDir == "" {
		options.netlogDir = filepath.Join(options.work, "netlog")
		if err := os.MkdirAll(options.netlogDir, 0o700); err != nil {
			return options, err
		}
	}
	// newServer still needs the explicit store for sidecar operations.
	options.hostLoginDisabled = disabled
	if options.store == "" {
		options.store = account.DefaultStoreDir()
	}
	return options, nil
}

func serve(ctx context.Context, server *mcp.Server, httpAddr string, api http.Handler, public bool) error {
	if httpAddr == "" {
		return server.Run(ctx, &mcp.StdioTransport{})
	}
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	local := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "" || (!public && !loopback(r.Host)) {
			http.Error(w, "local MCP clients only", http.StatusForbidden)
			return
		}
		if api != nil && (r.URL.Path == "/api/login" || strings.HasPrefix(r.URL.Path, "/api/login/")) {
			api.ServeHTTP(w, r)
			return
		}
		handler.ServeHTTP(w, r)
	})
	httpServer := &http.Server{Addr: httpAddr, Handler: local, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		httpServer.Shutdown(shutdownCtx)
	}()
	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
