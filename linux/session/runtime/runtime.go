// Package runtime ties one host session to the debug bridge and implements the
// runtime the MCP tools drive.
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jezek/xgb/xproto"
	"wmpf-lab/bridge"
	"wmpf-lab/bridge/cdp"
	"wmpf-lab/session"
	"wmpf-lab/session/account"
	"wmpf-lab/session/catalog"
	"wmpf-lab/session/debug"
	"wmpf-lab/session/dumpclient"
	"wmpf-lab/session/launch"
	"wmpf-lab/session/login"
	"wmpf-lab/session/mcpserver"
)

// Config describes the host and the debug bridge of one runtime.
type Config struct {
	// Host describes how the host process is run.
	Host session.Config
	// Debug enables the optional bridge and waits for it after native startup.
	Debug bool
	// TargetAddr is where the runtime's browser process connects, for example
	// 127.0.0.1:9421; an empty host or port selects the loopback interface or a
	// free port.
	TargetAddr string
	// CDPAddr is where CDP clients connect, for example 127.0.0.1:62000.
	CDPAddr string
	// AutoLogin enables host login for a reused root.
	AutoLogin bool
	// AccountStore selects the wxapkg-dump account.json backend. When non-empty
	// the host ticket and launch configuration are minted from account.json.
	AccountStore string
	// Dump is the wx-dump account service client. When set, the selected account
	// comes from a short-lived one-time launch lease and no account file is read.
	Dump *dumpclient.Client
	// AccountID optionally asserts the active wx-dump identity.
	AccountID string
	// BridgeAppID is the listed mini program used as the first hop for
	// unlisted targets; empty uses wx1644df8e4fe6f725.
	BridgeAppID string
	// JumpLib is libwmpf_jump.so; empty discovers it via WMPF_JUMP_LIB, beside
	// the host, or in build/.
	JumpLib string
	// Slot isolates the profile root and host work directory of a concurrent
	// session; zero uses the configured paths as-is.
	Slot int
	// DebugStateDir keeps dynamic state (userscripts, platform switch) shared
	// across concurrent sessions; empty uses <Host.WorkDir>/debug.
	DebugStateDir string
}

// Runtime is one applet's view of a shared host: it owns its CDP connection,
// diagnostics, window mapping and launch sequence. Runtimes created by one Pool
// share the underlying host process and debug bridge through shared.
type Runtime struct {
	cfg        Config
	op         sync.Mutex // serialises start, launch and shutdown
	launchSeq  uint64     // distinguishes fresh launches of the same AppID under op
	mu         sync.Mutex
	shared     *hostState
	current    *session.Session
	server     *bridge.Server
	appID      string // logical applet AppID of this runtime view
	connAppID  string // AppID whose bridge target this runtime's CDP connection pins to
	winMu      sync.Mutex
	winID      xproto.Window
	winBefore  map[xproto.Window]bool
	conn       *cdp.Session
	debugEpoch uint64 // increments on each setup/connect; two-hop waits for the target's epoch
	events     *cdp.Buffer
	network    networkSummary
	connected  bool
	launcher   *launch.Client
	local      *catalog.Local
	trace      nativeTrace
	// debugTools are the reference workbench's CDP tools; nil without a debug
	// channel.
	debugTools *debug.Service
	hasTicket  bool        // guarded by op, as is expiry
	ticketKey  string      // guarded by op; identifies the account/ticket source
	expiry     *time.Timer // active lifetime or idle host timeout

	guardedAppID string // under op, cleared when the protected session ends
	jumpLib      string // under op; preloaded libwmpf_jump.so path used by the host
	jumpTarget   string // under op; WMPF_JUMP_TARGET file read by the helper
	hostWorkDir  string // under op; scoped work directory of the running host

}

var _ mcpserver.Runtime = (*Runtime)(nil)

// New returns a runtime that is not started yet.
const defaultBridgeAppID = "wx1644df8e4fe6f725"

func New(cfg Config) *Runtime {
	return newWithHost(cfg, newHostState())
}

func newWithHost(cfg Config, host *hostState) *Runtime {
	if strings.TrimSpace(cfg.BridgeAppID) == "" {
		cfg.BridgeAppID = defaultBridgeAppID
	}
	if host == nil {
		host = newHostState()
	}
	rt := &Runtime{cfg: cfg, shared: host, launcher: launch.New()}
	if rt.DebugEnabled() {
		rt.debugTools = debug.New(rt)
		stateDir := rt.cfg.DebugStateDir
		if stateDir == "" && rt.cfg.Host.WorkDir != "" {
			stateDir = filepath.Join(rt.cfg.Host.WorkDir, "debug")
		}
		rt.debugTools.UseStateDir(stateDir)
	}
	return rt
}

func (r *Runtime) DebugEnabled() bool { return r.cfg.Debug || r.cfg.Host.DebugLib != "" }

// Slot reports the profile slot of this runtime instance.
func (r *Runtime) Slot() int { return r.cfg.Slot }

// BindCatalog shares the MCP server's profile index and its write lock.
func (r *Runtime) BindCatalog(local *catalog.Local) {
	r.op.Lock()
	defer r.op.Unlock()
	r.local = local
}

// Start runs the host and optional debug bridge. A second call does nothing.
func (r *Runtime) Start(ctx context.Context) error {
	r.op.Lock()
	defer r.op.Unlock()
	acct, err := r.account(ctx)
	if err != nil && r.cfg.AccountID != "" {
		return err
	}
	return r.start(ctx, acct)
}

func (r *Runtime) account(ctx context.Context) (*account.Account, error) {
	if r.cfg.Dump != nil {
		return account.LoadForService(ctx, r.cfg.Dump, r.cfg.AccountID)
	}
	if strings.TrimSpace(r.cfg.AccountStore) == "" {
		return nil, errors.New("no account store configured")
	}
	return account.LoadFor(r.cfg.AccountStore, r.cfg.AccountID)
}

// accountTicketKey identifies the account the host ticket was minted for.
func (r *Runtime) accountTicketKey(ctx context.Context) string {
	if r.cfg.Dump != nil {
		status, err := r.cfg.Dump.Status(ctx)
		if err != nil || status.Account == nil {
			return ""
		}
		ref := strings.TrimSpace(status.Account.Ref())
		if ref == "" {
			return ""
		}
		return "account:lease:" + strings.TrimSpace(status.SelectionRevision) + "\x00" + ref
	}
	if strings.TrimSpace(r.cfg.AccountStore) == "" {
		return ""
	}
	acct, err := r.account(ctx)
	if err != nil || acct == nil {
		return ""
	}
	return "account:" + acct.Path + "\x00" + acct.Identity
}

// accountChangedForHost reports whether the running host was started with a
// different account than the one currently selected.
func (r *Runtime) accountChangedForHost(ctx context.Context) bool {
	desired := r.accountTicketKey(ctx)

	h := r.shared
	h.mu.Lock()
	running := h.session != nil
	hasTicket, hostTicket := h.hasTicket, h.ticketKey
	h.mu.Unlock()
	if !running {
		return false
	}
	return hasTicket != (desired != "") || hostTicket != desired
}

func scopedRuntimePath(path, scope string) string {
	if scope == "" || path == "" {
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

// ScopedProfilePath returns the account-isolated runtime directory for path.
func ScopedProfilePath(path, scope string) string { return scopedRuntimePath(path, scope) }

// SlotProfilePath returns the concurrent-session directory for path.
func SlotProfilePath(path string, slot int) string {
	if slot <= 0 || path == "" {
		return path
	}
	return scopedRuntimePath(path, fmt.Sprintf("slot-%d", slot))
}

func (r *Runtime) start(ctx context.Context, acct *account.Account) error {
	accountMode := acct != nil
	ticketKey := ""
	if accountMode {
		ticketKey = "account:" + acct.Path + "\x00" + acct.Identity

	}
	h := r.shared
	h.mu.Lock()
	current, server := h.session, h.server
	hasTicket, hostTicket, hostJumpLib, hostJumpTarget, hostWorkDir := h.hasTicket, h.ticketKey, h.jumpLib, h.jumpTarget, h.workDir
	h.mu.Unlock()
	if current != nil {
		select {
		case <-current.Done():
		default:
			if hostTicket == ticketKey && hasTicket == accountMode {
				r.mu.Lock()
				r.jumpLib, r.jumpTarget, r.hostWorkDir = hostJumpLib, hostJumpTarget, hostWorkDir
				r.mu.Unlock()
				return nil
			}
			if current.AnyStarted() {
				return errors.New("saved login changed; close the active applet before switching login")
			}
		}
		// A host started before the first QR login cannot accept a ticket
		// after startup. Replace it before waiting on its old login result.
		if err := r.stopHost(ctx); err != nil {
			return err
		}
		server = nil
	}
	if r.DebugEnabled() && server == nil {
		started, err := bridge.Start(context.Background(), bridge.Options{
			TargetAddr:   r.cfg.TargetAddr,
			CDPAddr:      r.cfg.CDPAddr,
			OnDiagnostic: h.onDiagnostic,
		}, h.onBridgeEvent)
		if err != nil {
			return fmt.Errorf("starting the debug bridge: %w", err)
		}
		server = started
		h.mu.Lock()
		h.server = server
		h.mu.Unlock()
	}
	cfg := r.cfg.Host
	if accountMode {
		if scope := acct.ProfileScope(); scope != "" {
			cfg.RootDir = scopedRuntimePath(cfg.RootDir, scope)
			cfg.WorkDir = scopedRuntimePath(cfg.WorkDir, scope)
		}
	}
	if r.cfg.Slot > 0 {
		cfg.RootDir = SlotProfilePath(cfg.RootDir, r.cfg.Slot)
		cfg.WorkDir = SlotProfilePath(cfg.WorkDir, r.cfg.Slot)
	}
	if server != nil {
		cfg.CDPProbeApplet = h.probeApplet
		cfg.DebugURL = "ws://" + server.TargetAddress()
		if cfg.DebugLib == "" && len(cfg.HostCommand) > 0 {
			cfg.DebugLib = session.DiscoverDebugLib(cfg.HostCommand[0])
		}
	}
	if cfg.JumpLib == "" {
		if r.cfg.JumpLib != "" {
			cfg.JumpLib = r.cfg.JumpLib
		} else if len(cfg.HostCommand) > 0 {
			cfg.JumpLib = session.DiscoverJumpLib(cfg.HostCommand[0])
		}
	}
	if cfg.JumpLib != "" && cfg.JumpTargetFile == "" {
		cfg.JumpTargetFile = filepath.Join(cfg.WorkDir, "jump-target.txt")
	}
	r.mu.Lock()
	r.jumpLib, r.jumpTarget, r.hostWorkDir = cfg.JumpLib, cfg.JumpTargetFile, cfg.WorkDir
	r.mu.Unlock()
	h.mu.Lock()
	h.jumpLib, h.jumpTarget, h.workDir, h.rootDir = cfg.JumpLib, cfg.JumpTargetFile, cfg.WorkDir, cfg.RootDir
	h.mu.Unlock()
	hostCmd := append([]string(nil), cfg.HostCommand...)
	if r.cfg.AutoLogin || accountMode {
		if !session.HasLoginFlag(hostCmd) {
			hostCmd = append(hostCmd, "-auto-login")
		}
	}
	if accountMode {
		ticket := strings.TrimSpace(acct.LaunchTicket())
		fresh, terr := r.launcher.LoginTicketForAccount(ctx, acct)
		if terr == nil && strings.TrimSpace(fresh) != "" {
			ticket = strings.TrimSpace(fresh)
		} else if ticket == "" {
			return fmt.Errorf("minting the login buffer: %w", terr)
		}
		ticketPath := filepath.Join(cfg.WorkDir, "login.txt")
		if err := login.WritePrivate(ticketPath, []byte(ticket)); err != nil {
			return fmt.Errorf("writing the login buffer: %w", err)
		}
		hostCmd = append(hostCmd, "-login-buffer", ticketPath)

	}
	cfg.HostCommand = hostCmd
	if cfg.LoginTimeout == 0 && session.HasLoginFlag(cfg.HostCommand) {
		cfg.LoginTimeout = session.DefaultLoginTimeout
	}
	current, err := session.New(cfg)
	if err != nil {
		return err
	}
	// The host outlives the call that started it; Shutdown stops it.
	if err := current.Start(context.Background()); err != nil {
		return fmt.Errorf("starting the host: %w", err)
	}
	h.mu.Lock()
	h.session = current
	h.hasTicket = ticketKey != ""
	h.ticketKey = ticketKey
	h.mu.Unlock()
	r.mu.Lock()
	r.current = current
	r.server = server
	r.hasTicket = ticketKey != ""
	r.ticketKey = ticketKey
	r.mu.Unlock()
	return nil
}

// TargetAddress is the address the runtime's browser process has to dial.
func (r *Runtime) TargetAddress() string {
	_, server := r.shared.current()
	if server == nil {
		return ""
	}
	return server.TargetAddress()
}

func (r *Runtime) session() *session.Session {
	current, _ := r.shared.current()
	return current
}

func (r *Runtime) pinAppID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.connAppID != "" {
		return r.connAppID
	}
	return r.appID
}

// promoteRoute moves this runtime's pinned debug target from the bridge applet
// to the real applet after a two-hop jump.
func (r *Runtime) promoteRoute(oldApp, newApp string) {
	r.shared.relabelApp(oldApp, newApp)
	r.mu.Lock()
	r.connAppID = newApp
	conn := r.conn
	r.conn = nil
	r.mu.Unlock()
	if conn != nil {
		conn.Close()
	}
}

func (r *Runtime) Launch(ctx context.Context, req mcpserver.LaunchRequest) (mcpserver.LaunchResult, error) {
	r.op.Lock()
	defer r.op.Unlock()
	return r.launchLocked(ctx, req)
}

// OpenProject reuses the project's session or starts it normally on an idle
// host. A later launch of the same applet invalidates the returned check.
func (r *Runtime) OpenProject(ctx context.Context, id string) (func() bool, error) {
	r.op.Lock()
	defer r.op.Unlock()
	if active := r.Status(ctx); active.Started && active.AppID != id {
		return nil, errors.New("another applet is active; close it before opening the project")
	}
	if _, err := r.launchLocked(ctx, mcpserver.LaunchRequest{AppID: id, Reuse: true, Timeout: 90 * time.Second}); err != nil {
		return nil, err
	}
	seq := r.launchSeq
	return func() bool {
		r.op.Lock()
		defer r.op.Unlock()
		s := r.Status(ctx)
		return r.launchSeq == seq && s.Started && s.AppID == id
	}, nil
}

func (r *Runtime) launchLocked(ctx context.Context, req mcpserver.LaunchRequest) (mcpserver.LaunchResult, error) {
	ctx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()
	var result mcpserver.LaunchResult
	if err := ctx.Err(); err != nil {
		return result, err
	}
	// A host started under a previous account cannot serve the newly selected
	// account: tear it down before considering reuse so the launch below mints
	// a fresh configuration and ticket for the active account.
	if r.accountChangedForHost(ctx) {
		if err := r.stopHost(ctx); err != nil {
			return result, err
		}
	}
	if req.Reuse {
		status := r.Status(ctx)
		result.Reused = status.Started && status.AppID == req.AppID
	}
	var info launchInfo
	if !result.Reused {
		if err := r.launch(ctx, req, false, &info); err != nil {
			result.TwoHopStage, result.TwoHopFailure = info.TwoHopStage, info.TwoHopFailure
			result.LaunchMode, result.ListingState, result.ListingReason = info.LaunchMode, info.ListingState, info.ListingReason
			return result, err
		}
	} else if req.Lifetime != nil {
		r.scheduleStop(*req.Lifetime)
	}
	if req.HideWindow != nil {
		if _, err := r.setVisibility(ctx, req.AppID, *req.HideWindow); err != nil {
			if info.LaunchMode != "two_hop" {
				return result, fmt.Errorf("applet started but setting window visibility failed: %w", err)
			}
		}
	}
	result.Status = r.Status(ctx)
	if !result.Started || result.AppID != req.AppID {
		return result, session.ErrHostExited
	}
	result.RequestedAppID = info.RequestedAppID
	result.ActiveAppID = result.Status.AppID
	result.Jumped = info.LaunchMode == "two_hop" && result.Status.AppID == info.RequestedAppID
	result.LaunchMode = info.LaunchMode
	if result.LaunchMode == "" {
		result.LaunchMode = "direct"
	}
	result.ListingState, result.ListingReason = info.ListingState, info.ListingReason
	result.BridgeHidden, result.BridgeClosed = info.BridgeHidden, info.BridgeClosed
	result.RequestedHideWindow, result.HideWindow = info.RequestedHideWindow, info.HideWindow
	if info.LaunchMode == "two_hop" {
		result.HideWindow = req.HideWindow != nil && *req.HideWindow
	}
	return result, nil
}

func (r *Runtime) launch(ctx context.Context, req mcpserver.LaunchRequest, relaunch bool, info *launchInfo) (err error) {
	// Reuse never enters launch. Refuse replacements before requesting
	// configuration or touching the active session's launch sequence.
	if r.guardedAppID != "" {
		if active := r.Status(ctx); active.Started && active.AppID == r.guardedAppID {
			r.trace.record("route.guard", "blocked")
			return errors.New("route.guard protects the active applet from MCP navigation and fresh launches")
		}
		r.guardedAppID = ""
	}
	appID, cfgPath, entry := req.AppID, req.CfgPath, req.Entry
	r.mu.Lock()
	r.appID = appID
	r.mu.Unlock()
	if info != nil {
		info.RequestedAppID = appID
		info.LaunchMode = "direct"
	}
	acct, accountErr := r.account(ctx)
	if accountErr != nil && (cfgPath == "" || r.cfg.AccountID != "") {
		return fmt.Errorf("online launch: no saved login; select a wx-dump account (-store) or provide cfg_path: %w", accountErr)
	}
	r.trace = nativeTrace{id: appID}
	r.launchSeq++
	stage := "host"
	var pending *pendingLaunch
	var current *session.Session
	launchAppID := appID
	launchStarted := false
	defer func() {
		if pending != nil {
			if err != nil && !launchStarted {
				r.shared.finishLaunch(pending, true)
				r.shared.removeApplet(appID)
				if current != nil {
					current.AbandonApplet(pending.appID)
				}
				r.disconnectClient()
			} else {
				r.shared.finishLaunch(pending, false)
			}
		}
		if err != nil {
			step := nativeStep{Action: stage, Result: "failed"}
			var failure *session.LaunchError
			if errors.As(err, &failure) {
				step.Code = failure.Code
			}
			r.trace.append(step)
			interrupted := (stage == "close" || stage == "launch" || stage == "applet_event") &&
				(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))
			hostBroken := errors.Is(err, session.ErrHostExited) || errors.Is(err, session.ErrLoginRefused) || (failure != nil && failure.InvalidatesSession())
			if hostBroken || (interrupted && r.shared.othersRunning(appID) == 0) {
				if stopErr := r.stopHost(ctx); stopErr != nil {
					err = errors.Join(err, stopErr)
				}
			} else if interrupted && current != nil {
				closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				_, _ = current.CloseApplet(closeCtx, launchAppID)
				cancel()
			}
		}
	}()
	if err := r.start(ctx, acct); err != nil {
		return err
	}
	current = r.session()
	stage = "configuration"
	var launchConfig []byte
	var listingState string
	twoHop := false
	bridgeAppID := strings.TrimSpace(req.BridgeAppID)
	if bridgeAppID == "" {
		bridgeAppID = r.cfg.BridgeAppID
	}
	if cfgPath != "" {
		data, err := os.ReadFile(cfgPath)
		if err != nil {
			return fmt.Errorf("reading the launch configuration: %w", err)
		}
		launchConfig = data
		r.trace.record(stage, "file")
	} else {
		// A cold login can take seconds. Request the timestamped configuration
		// only after login succeeds, using the same selection as the host.
		stage = "login"
		if err := current.WaitLogin(ctx); err != nil {
			return err
		}
		r.trace.record(stage, "succeeded")
		stage = "configuration"
		if r.accountChangedForHost(ctx) {
			return errors.New("wx-dump selection changed during launch")
		}
		listing := launch.Listing{AppID: appID, State: "listed", Listed: true}
		if !relaunch {
			if req.ForceTwoHop {
				listing = launch.Listing{AppID: appID, State: "unlisted", Reason: "调用方显式指定 force_two_hop=true"}
			} else {
				var lerr error
				listing, lerr = r.launcher.ClassifyForAccount(ctx, acct, appID)
				if lerr != nil || listing.State == "invalid" {
					if launch.ValidAppID(bridgeAppID) && !relaunch {
						reason := "应用宝详情校验瞬时失败，已自动降级二跳"
						if lerr != nil {
							reason += ": " + lerr.Error()
						}
						listing = launch.Listing{AppID: appID, State: "unlisted", Reason: reason}
					} else {
						if lerr != nil {
							return fmt.Errorf("classifying launch target: %w", lerr)
						}
						return fmt.Errorf("应用宝详情校验失败（invalid）：%s", listing.Reason)
					}
				}
			}
			pcmgr := account.CanonicalProvider(acct.Provider) == account.ProviderPcmgr
			if pcmgr && !req.ForceTwoHop {
				listing = launch.Listing{AppID: appID, State: "listed", Listed: true}
			}
			if info != nil {
				info.ListingState, info.ListingReason = listing.State, listing.Reason
			}
			switch listing.State {
			case "listed":
				listingState = "listed"
			case "unlisted":
				if relaunch {
					listingState = listing.State
				} else {
					if !r.DebugEnabled() {
						return errors.New("二跳需要调试桥，请先启用调试（-debug / libwmpf_debug.so）")
					}
					if !launch.ValidAppID(bridgeAppID) {
						return fmt.Errorf("未配置可用的跳板小程序（bridge_appid=%q）；请在设置里填入本机已安装小程序的 appid", bridgeAppID)
					}
					r.mu.Lock()
					jumpLib, jumpTarget := r.jumpLib, r.jumpTarget
					r.mu.Unlock()
					if jumpLib == "" || jumpTarget == "" {
						return errors.New("二跳 native hook 未安装：未找到 libwmpf_jump.so（可用 -jump-lib 或 WMPF_JUMP_LIB 指定），且宿主启动时未预加载")
					}
					if r.armJumpTarget(jumpTarget, appID) != nil {
						return errors.New("二跳 hook 准备失败：无法写入目标 appid 文件")
					}
					defer r.disarmJumpTarget(jumpTarget)
					twoHop = true
					launchAppID = bridgeAppID
					listingState = listing.State
					if info != nil {
						info.LaunchMode = "two_hop"
						info.BridgeAppID = bridgeAppID
					}
				}
			default:
				if listing.Reason != "" {
					return fmt.Errorf("小程序当前不能直启（%s）：%s", listing.State, listing.Reason)
				}
				return fmt.Errorf("小程序当前不能直启（%s）", listing.State)
			}
		}
		minted, err := r.launcher.MintLaunchForAccount(ctx, acct, launchAppID, entry)
		if err != nil {
			var refused *launch.VendorError
			if errors.As(err, &refused) {
				return fmt.Errorf("launch provider rejected request (code=%s)", refused.Code)
			}
			return fmt.Errorf("obtaining launch configuration: %w", err)
		}
		if r.accountChangedForHost(ctx) {
			return errors.New("wx-dump selection changed during launch")
		}
		launchConfig = minted.Config
		if listingState == "" {
			listingState = minted.Meta.ListingState
		}
		r.trace.record("catalog", listingState)
		r.trace.record(stage, "issued")
	}
	if relaunch {
		// Keep the current page until authorization succeeds. The existing
		// lifetime still belongs to this applet, even across navigation.
		if err := ctx.Err(); err != nil {
			return err
		}
		stage = "close"
		if active := current.StatusOf(appID); !active.Started {
			return errors.New("applet changed before navigation")
		}
		if err := r.requestClose(ctx, current, appID); err != nil {
			return err
		}
		r.forgetWindow()
	}
	stage = "launch"
	r.shared.register(appID, r)
	r.mu.Lock()
	r.connAppID = launchAppID
	r.mu.Unlock()
	r.beginWindowClaim()
	pending = r.shared.beginLaunch(launchAppID, r)
	if r.DebugEnabled() {
		r.mu.Lock()
		r.resetDiagnostics(true)
		r.mu.Unlock()
	}
	result, err := current.Launch(ctx, launchAppID, launchConfig)
	if err != nil {
		return err
	}
	if !result.Accepted {
		return fmt.Errorf("the host rejected the launch of %s: code %d %s", launchAppID, result.Code, result.Error)
	}
	if pending != nil && pending.early {
		// A debug target that connected before this launch is now ours; the
		// CDP probe still decides readiness.
		r.setConnected(true)
		r.mu.Lock()
		r.resetDiagnostics(true)
		r.mu.Unlock()
	}
	r.trace.record(stage, "accepted")
	stage = "applet_event"
	if err := current.WaitStartedFor(ctx, launchAppID); err != nil {
		return err
	}
	launchStarted = true
	r.trace.record(stage, "started")
	if req.Lifetime != nil && *req.Lifetime > 0 {
		r.scheduleStop(*req.Lifetime)
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *req.Lifetime)
		defer cancel()
	} else if !relaunch {
		r.scheduleStop(0)
	}
	if !twoHop && r.local != nil && cfgPath == "" {
		status := current.StatusOf(appID)
		if status.Started && status.AppID == appID {
			r.claimWindow(ctx, status.PID)
			name := r.ownWindowName()
			if name == "" {
				r.trace.record("index", "name_unavailable")
			} else if err := r.local.RecordLaunch(ctx, appID, name, listingState); err != nil {
				r.trace.record("index", "failed")
			} else {
				r.trace.record("index", "updated")
			}
		}
	}
	if !r.DebugEnabled() {
		if twoHop {
			return errors.New("二跳需要调试桥，但调试桥未启用")
		}
		return nil
	}
	stage = "debug"
	if err := current.WaitReadyFor(ctx, launchAppID); err != nil {
		return fmt.Errorf("%s did not become debuggable: %w", launchAppID, err)
	}
	r.trace.record(stage, "ready")
	if boot := current.StatusOf(launchAppID); boot.PID > 0 {
		r.claimWindow(ctx, boot.PID)
	}
	if twoHop {
		stage = "two_hop"
		hopErr := r.completeTwoHop(ctx, current, appID, launchAppID, req, info)
		if hopErr != nil {
			if r.shared.othersRunning(appID) == 0 {
				if stopErr := r.stopHost(context.WithoutCancel(ctx)); stopErr != nil {
					return errors.Join(hopErr, stopErr)
				}
			}
			return hopErr
		}
		stage = "debug"
		if r.local != nil {
			status := current.StatusOf(appID)
			if status.Started && status.AppID == appID {
				r.claimWindow(ctx, status.PID)
				name := r.ownWindowName()
				if name == "" {
					r.trace.record("index", "name_unavailable")
				} else if err := r.local.RecordLaunch(ctx, appID, name, listingState); err != nil {
					r.trace.record("index", "failed")
				} else {
					r.trace.record("index", "updated")
				}
			}
		}
	}
	// Re-apply the stored platform wrapper and userscripts once the applet's
	// context exists. Best effort: hooks never fail the launch.
	if r.debugTools != nil {
		r.debugTools.AfterLaunch(ctx, appID)
	}
	return nil
}

func (r *Runtime) CloseApplet(ctx context.Context, appID string, keepWarm bool) error {
	r.op.Lock()
	defer r.op.Unlock()
	return r.closeApplet(ctx, appID, keepWarm)
}

// closeApplet runs under r.op. It closes one applet on the shared host; the
// host process is stopped only when its last applet is gone and keepWarm is false.
func (r *Runtime) closeApplet(ctx context.Context, appID string, keepWarm bool) error {
	current := r.session()
	if current == nil {
		return errors.New("the host is not running")
	}
	if appID == "" {
		appID = r.appID
	}
	if err := r.requestClose(ctx, current, appID); err != nil {
		return err
	}
	current.AbandonApplet(appID)
	r.shared.removeApplet(appID)
	if r.appID == appID {
		r.guardedAppID = ""
		r.disconnectClient()
		r.forgetWindow()
	}
	if r.shared.count() == 0 {
		if !keepWarm {
			return r.stopHost(ctx)
		}
		r.scheduleStop(5 * time.Minute)
	}
	return nil
}

func (r *Runtime) requestClose(ctx context.Context, current *session.Session, appID string) error {
	result, err := current.CloseApplet(ctx, appID)
	if err != nil {
		return err
	}
	if !result.Accepted || result.Code != 0 {
		return fmt.Errorf("the host rejected closing %s: code %d %s", appID, result.Code, result.Error)
	}
	if r.trace.id == appID {
		r.trace.record("close", "accepted")
	}
	return nil
}

// scheduleStop runs under op. Stop cannot retract an already queued callback,
// so the callback must still own the timer when it acquires the lock.
func (r *Runtime) scheduleStop(after time.Duration) {
	if r.expiry != nil {
		r.expiry.Stop()
		r.expiry = nil
	}
	if after <= 0 {
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(after, func() {
		r.op.Lock()
		defer r.op.Unlock()
		if r.expiry != timer {
			return
		}
		r.trace.record("timeout", "expired")
		if r.appID != "" && r.shared.count() > 1 {
			_ = r.closeApplet(context.Background(), r.appID, false)
			return
		}
		_ = r.stopHost(context.Background())
	})
	r.expiry = timer
}

func (r *Runtime) Shutdown(ctx context.Context) error {
	r.op.Lock()
	defer r.op.Unlock()
	r.trace = nativeTrace{}
	return r.stopHost(ctx)
}

// stopHost runs under r.op. Recovery keeps the failed launch trace available.
func (r *Runtime) stopHost(ctx context.Context) error {
	r.scheduleStop(0)
	r.hasTicket = false
	r.ticketKey = ""
	r.guardedAppID = ""
	r.mu.Lock()
	r.current, r.server = nil, nil
	r.mu.Unlock()
	return r.shared.stop(ctx, r)
}

func (r *Runtime) Status(context.Context) mcpserver.Status {
	r.mu.Lock()
	appID, connected := r.appID, r.connected
	r.mu.Unlock()
	current, _ := r.shared.current()
	status := mcpserver.Status{Host: "stopped", CDP: "disconnected"}
	if !r.DebugEnabled() {
		status.CDP = "disabled"
	} else if connected {
		status.CDP = "connected"
	}
	if current == nil {
		return status
	}
	var snapshot session.Status
	if appID != "" {
		snapshot = current.StatusOf(appID)
	} else {
		snapshot = current.Status()
	}
	status.Host, status.PID = snapshot.State, snapshot.PID
	status.Started, status.AppID = snapshot.Started, snapshot.AppID
	status.Ready = snapshot.Ready && connected
	for _, event := range snapshot.LastEvents {
		status.LastEvents = append(status.LastEvents, mcpserver.Event{
			Time: event.Time, Name: event.Name, Kind: event.Kind, AppID: event.AppID,
			Code: event.Code, Message: event.Message, Error: event.Error, Text: event.Text,
		})
	}
	return status
}

// connection returns the CDP connection to the bridge, dialling it if needed.
func (r *Runtime) connection(ctx context.Context) (*cdp.Session, error) {
	r.mu.Lock()
	conn := r.conn
	r.mu.Unlock()
	_, server := r.shared.current()
	if conn != nil {
		return conn, nil
	}
	if server == nil {
		return nil, errors.New("the debug bridge is not running")
	}
	target := "ws://" + server.CDPAddress() + "/browser"
	if pin := r.pinAppID(); pin != "" {
		target += "?appid=" + pin
	}
	dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	dialled, err := cdp.Dial(dialCtx, target)
	if err != nil {
		return nil, fmt.Errorf("connecting to the debug bridge: %w", err)
	}
	r.mu.Lock()
	conn, r.conn = dialled, dialled
	r.mu.Unlock()
	return conn, nil
}

func (r *Runtime) Send(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, error) {
	conn, err := r.connection(ctx)
	if err != nil {
		return nil, err
	}
	result, err := conn.Send(ctx, method, params, "")
	if err != nil {
		r.dropIfClosed(conn)
		return nil, err
	}
	return result, nil
}

// dropIfClosed forgets a connection the peer ended, so the next command dials a
// new one; a command the applet merely answered with an error keeps it.
func (r *Runtime) dropIfClosed(conn *cdp.Session) {
	select {
	case <-conn.Done():
		r.mu.Lock()
		if r.conn == conn {
			r.conn = nil
		}
		r.mu.Unlock()
	default:
	}
}

func (r *Runtime) Evaluate(ctx context.Context, expression string, awaitPromise bool) (mcpserver.Evaluation, error) {
	return r.evaluate(ctx, expression, awaitPromise)
}

func (r *Runtime) evaluate(ctx context.Context, expression string, awaitPromise bool) (mcpserver.Evaluation, error) {
	params, err := json.Marshal(map[string]any{
		"expression":    expression,
		"returnByValue": true,
		"awaitPromise":  awaitPromise,
	})
	if err != nil {
		return mcpserver.Evaluation{}, err
	}
	result, err := r.Send(ctx, "Runtime.evaluate", params)
	if err != nil {
		return mcpserver.Evaluation{}, err
	}
	var outcome struct {
		Result struct {
			Type        string          `json:"type"`
			Value       json.RawMessage `json:"value"`
			Description string          `json:"description"`
		} `json:"result"`
		Exception *struct {
			Text      string `json:"text"`
			Exception *struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(result, &outcome); err != nil {
		return mcpserver.Evaluation{}, fmt.Errorf("Runtime.evaluate returned %s: %w", result, err)
	}
	if outcome.Exception != nil {
		text := outcome.Exception.Text
		if outcome.Exception.Exception != nil && outcome.Exception.Exception.Description != "" {
			text = outcome.Exception.Exception.Description
		}
		return mcpserver.Evaluation{}, fmt.Errorf("the expression threw: %s", text)
	}
	evaluation := mcpserver.Evaluation{Type: outcome.Result.Type, Description: outcome.Result.Description}
	if len(outcome.Result.Value) != 0 {
		if err := json.Unmarshal(outcome.Result.Value, &evaluation.Value); err != nil {
			return mcpserver.Evaluation{}, fmt.Errorf("Runtime.evaluate returned %s: %w", result, err)
		}
	}
	return evaluation, nil
}

// cdpReady reports whether CDP answers inside the applet.
func (r *Runtime) cdpReady(ctx context.Context) bool {
	evaluation, err := r.evaluate(ctx, "1+1", false)
	return err == nil && evaluation.Value == float64(2)
}
