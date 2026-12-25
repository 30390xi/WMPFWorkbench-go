// wmpf-session runs one standalone WMPF host, forwards its events as JSON lines
// and, with -launch, waits for the target applet's native startup event.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"wmpf-lab/session"
	"wmpf-lab/session/account"
	launchpkg "wmpf-lab/session/launch"
	"wmpf-lab/session/login"
	"wmpf-lab/session/profile"
)

func main() {
	var hostArgs session.FlagList
	var (
		host          = flag.String("host", "", "wmpfhost executable")
		root          = flag.String("root", "", "wmpf_root_dir of the runtime (default ~/.wmpf-lab/root)")
		runtime       = flag.String("runtime", "/opt/wechat/RadiumWMPF", "directory that holds runtime/, the library appends /runtime itself")
		productID     = flag.Int("product-id", 3000, "product id passed to the host")
		clientVersion = flag.Uint64("client-version", 1661404927, "client version passed to the host")
		work          = flag.String("work", "", "directory for commands, launch inputs and host.stderr (default ~/.wmpf-lab/work)")
		display       = flag.String("display", "", "DISPLAY for the host and its runtime")
		noHTTPProxy   = flag.Bool("host-no-http-proxy", false, "omit HTTP_PROXY and HTTPS_PROXY from the host environment only")
		debugLib      = flag.String("debug-lib", "", "LD_PRELOAD library activating WeChatAppEx DevTools (default: libwmpf_debug.so beside -host when -debug-url is set)")
		debugURL      = flag.String("debug-url", "", "WebSocket URL passed in WMPF_DEBUG_URL to the debug library")
		autoLogin     = flag.Bool("auto-login", false, "use the wx-dump account when present, otherwise reuse the host root")
		store         = flag.String("store", "", "wxapkg-dump account directory containing account.json")
		accountID     = flag.String("account", "", "require this identity/openid to be selected in wx-dump")
		launch        = flag.String("launch", "", "appid to launch")
		cfgPath       = flag.String("cfg", "", "file holding the launch configuration bytes")
		wait          = flag.Duration("wait", 90*time.Second, "timeout for the host to accept and start the applet")
		keep          = flag.Bool("keep", false, "keep the applet open after startup until a signal")
	)
	flag.Var(&hostArgs, "host-arg", "argument passed to the host before its standard flags; repeatable")
	flag.Parse()
	options := sessionOptions{
		host: *host, hostArgs: hostArgs, root: *root, runtime: *runtime, productID: *productID,
		clientVersion: *clientVersion, work: *work, display: *display, noHTTPProxy: *noHTTPProxy,
		debugLib: *debugLib, debugURL: *debugURL, autoLogin: *autoLogin,
		store: *store, accountID: *accountID,
	}
	if err := run(options, *launch, *cfgPath, *wait, *keep); err != nil {
		fmt.Fprintln(os.Stderr, "wmpf-session:", err)
		os.Exit(1)
	}
}

// resolve fills profile defaults. With -auto-login, use the wx-dump mirror
// when present. Explicit paths always take precedence.
func resolve(options sessionOptions) (sessionOptions, error) {
	disabled, err := session.HostLoginDisabled(options.autoLogin, options.accountID, options.hostArgs)
	if err != nil {
		return options, err
	}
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
	if disabled {
		options.store = ""
		return options, nil
	}
	if options.store == "" && (options.autoLogin || options.accountID != "") {
		dir := account.DefaultStoreDir()
		if options.accountID != "" || fileExists(account.ResolveFile(dir)) {
			options.store = dir
		}
	}
	return options, nil
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

// scopedPath isolates a runtime root/work directory for non-appstore channels.
func scopedPath(path, scope string) string {
	if scope == "" {
		return path
	}
	base := filepath.Base(path)
	dir := filepath.Dir(path)
	switch base {
	case "root":
		return filepath.Join(dir, "root-"+scope)
	case "work":
		return filepath.Join(dir, "work-"+scope)
	default:
		return path + "-" + scope
	}
}

type sessionOptions struct {
	host                         string
	hostArgs                     []string
	root, runtime, work, display string
	noHTTPProxy                  bool
	debugLib, debugURL           string
	autoLogin                    bool
	store                        string
	accountID                    string
	productID                    int
	clientVersion                uint64
}

func run(options sessionOptions, launch, cfgPath string, wait time.Duration, keep bool) error {
	options, err := resolve(options)
	if err != nil {
		return err
	}
	if options.host == "" {
		return errors.New("-host is required")
	}
	if launch != "" && cfgPath == "" && options.store == "" {
		return errors.New("-launch needs -cfg unless -store account mode is used")
	}
	ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	accountMode := options.store != ""
	var acct *account.Account
	if accountMode {
		acct, err = account.LoadFor(options.store, options.accountID)
		if err != nil {
			return fmt.Errorf("reading wx-dump account: %w", err)
		}
		if scope := acct.ProfileScope(); scope != "" {
			options.root = scopedPath(options.root, scope)
			options.work = scopedPath(options.work, scope)
		}
	}
	if err := os.MkdirAll(options.work, 0o700); err != nil {
		return err
	}
	hostCommand := append([]string{options.host}, options.hostArgs...)
	if accountMode {
		if !session.HasLoginFlag(hostCommand) {
			hostCommand = append(hostCommand, "-auto-login")
		}
		if !hasArgFlag(hostCommand, "-login-buffer") {
			ticket := strings.TrimSpace(acct.LaunchTicket())
			fresh, terr := launchpkg.New().LoginTicketForAccount(ctx, acct)
			if terr == nil && strings.TrimSpace(fresh) != "" {
				ticket = strings.TrimSpace(fresh)
			} else if ticket == "" {
				return fmt.Errorf("minting the login buffer: %w", terr)
			}
			ticketPath := filepath.Join(options.work, "login.txt")
			if werr := login.WritePrivate(ticketPath, []byte(ticket)); werr != nil {
				return fmt.Errorf("writing the login buffer: %w", werr)
			}
			hostCommand = append(hostCommand, "-login-buffer", ticketPath)
		}
	} else if options.autoLogin && !session.HasLoginFlag(hostCommand) {
		hostCommand = append(hostCommand, "-auto-login")
	}
	debugLib := options.debugLib
	if debugLib == "" && options.debugURL != "" {
		debugLib = session.DiscoverDebugLib(options.host)
	}
	var loginTimeout time.Duration
	if session.HasLoginFlag(hostCommand) {
		loginTimeout = session.DefaultLoginTimeout
	}
	current, err := session.New(session.Config{
		HostCommand:   hostCommand,
		RootDir:       options.root,
		RuntimeDir:    options.runtime,
		ProductID:     options.productID,
		ClientVersion: options.clientVersion,
		WorkDir:       options.work,
		Display:       options.display,
		DebugLib:      debugLib,
		NoHTTPProxy:   options.noHTTPProxy,
		DebugURL:      options.debugURL,
		LoginTimeout:  loginTimeout,
	})
	if err != nil {
		return err
	}
	events, cancel := current.Subscribe()
	defer cancel()
	if err := current.Start(ctx); err != nil {
		return err
	}
	go func() {
		for {
			select {
			case event := <-events:
				line, _ := json.Marshal(event)
				fmt.Println(string(line))
			case <-current.Done():
				return
			}
		}
	}()
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		current.Shutdown(shutdownCtx)
	}()

	waitForExit := func() error {
		select {
		case <-ctx.Done():
			return nil
		case <-current.Done():
			return session.ErrHostExited
		}
	}
	if launch == "" {
		return waitForExit()
	}
	waitCtx, cancelWait := context.WithTimeout(ctx, wait)
	defer cancelWait()
	var launchConfig []byte
	if cfgPath != "" {
		launchConfig, err = os.ReadFile(cfgPath)
		if err != nil {
			return err
		}
	} else {
		if err := current.WaitLogin(waitCtx); err != nil {
			return err
		}
		latest, lerr := account.LoadFor(options.store, options.accountID)
		if lerr != nil {
			return fmt.Errorf("reading wx-dump account: %w", lerr)
		}
		minted, merr := launchpkg.New().MintLaunchForAccount(waitCtx, latest, launch, "")
		if merr != nil {
			return fmt.Errorf("obtaining launch configuration: %w", merr)
		}
		launchConfig = minted.Config
	}
	result, err := current.Launch(waitCtx, launch, launchConfig)
	if err != nil {
		return err
	}
	if !result.Accepted {
		return fmt.Errorf("launch of %s was rejected: code %d %s", launch, result.Code, result.Error)
	}
	if err := current.WaitStarted(waitCtx); err != nil {
		return err
	}
	if !keep {
		return nil
	}
	return waitForExit()
}

func hasArgFlag(args []string, flagName string) bool {
	for _, arg := range args {
		if arg == flagName || strings.HasPrefix(arg, flagName+"=") {
			return true
		}
	}
	return false
}
