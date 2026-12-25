//go:build unix

// Package session runs one standalone WMPF host process and drives its applets
// through the host's command-file and stdout-event protocol.
//
// The host is started in its own process group. Commands are written as files
// named %06d-<req>.cmd into the session's command directory; the host answers
// each with one JSON line on stdout and reports everything else as JSON lines
// too. A session is ready for debugging once the host reported the applet as
// started and either the debug bridge saw its context or CDP answers in it.
package session

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	historyLimit   = 200
	stopGrace      = 5 * time.Second
	probeInterval  = 300 * time.Millisecond
	subscriberSize = 256
	maxEventLine   = 1 << 20
)

// ErrHostExited is wrapped by every error that is caused by the host process ending.
var ErrHostExited = errors.New("host exited")

// ErrLoginRefused indicates a terminal login result for this host process.
var ErrLoginRefused = errors.New("the runtime refused the login")

// Event is one line the host reported on stdout. The JSON tags are the host's
// field names; a line that is not JSON arrives as a "stdout" event in Text.
type Event struct {
	Time     time.Time `json:"time"`
	Name     string    `json:"event"`
	Req      string    `json:"req,omitempty"`
	Cmd      string    `json:"cmd,omitempty"`
	Kind     string    `json:"kind,omitempty"`
	AppID    string    `json:"appid,omitempty"`
	Code     int       `json:"code,omitempty"`
	Message  string    `json:"message,omitempty"`
	Error    string    `json:"error,omitempty"`
	Accepted bool      `json:"accepted,omitempty"`
	Text     string    `json:"text,omitempty"`
}

// Config describes one host run.
type Config struct {
	// HostCommand is the host's argv[0] and its fixed arguments.
	HostCommand []string
	// RootDir is the runtime's wmpf_root_dir, passed as -root.
	RootDir string
	// RuntimeDir is the runtime directory, passed as -runtime.
	RuntimeDir string
	// ProductID and ClientVersion are passed as -product-id and -client-version.
	ProductID     int
	ClientVersion uint64
	// WorkDir holds the command directory, the launch inputs and host.stderr.
	WorkDir string
	// Display is the DISPLAY value for the host and its runtime.
	Display string
	// NoHTTPProxy omits HTTP(S) proxy variables only from the host process tree.
	NoHTTPProxy bool
	// DebugLib is the LD_PRELOAD library that activates WeChatAppEx's DevTools
	// WebSocket client (for example libwmpf_debug.so).
	DebugLib string
	// DebugURL is the WebSocket URL passed in WMPF_DEBUG_URL to DebugLib.
	DebugURL string
	// JumpLib is the LD_PRELOAD helper that rewrites the AppID argument of
	// WeChatAppEx's JsApiNavigateToMiniProgram (libwmpf_jump.so).
	JumpLib string
	// JumpTargetFile is passed in WMPF_JUMP_TARGET; the helper reads the target
	// AppID from this file only while a two-hop jump is armed.
	JumpTargetFile string
	// CDPProbe reports whether CDP answers inside the applet; nil skips the probe.
	CDPProbe func(context.Context) bool
	// CDPProbeApplet is the concurrent-session form of CDPProbe, keyed by AppID.
	CDPProbeApplet func(context.Context, string) bool
	// LoginTimeout, when positive, makes Launch wait this long for the outcome
	// of the host's login call first: the runtime starts no applet before it is
	// logged in. It goes with the ticket or -auto-login the host is started with.
	LoginTimeout time.Duration
}

// Result is the host's answer to one command.
type Result struct {
	Accepted bool
	Code     int
	Error    string
}

// Status is a snapshot of a session.
type Status struct {
	State      string  `json:"state"`
	PID        int     `json:"pid"`
	AppID      string  `json:"appid,omitempty"`
	Started    bool    `json:"started"`
	Ready      bool    `json:"ready"`
	LastEvents []Event `json:"last_events"`
}

// generation is one launch's readiness. A new launch installs a new one, so a
// signal of an earlier launch can never complete the current one.
type generation struct {
	launchDone         chan struct{}
	launchCode         int
	launchOnce         sync.Once
	applet, setup, cdp bool
	ready              chan struct{}
	once               sync.Once
}

type readiness struct {
	mu      sync.Mutex
	gens    map[string]*generation
	current string
}

var neverReady = make(chan struct{})

func newReadiness() *readiness {
	return &readiness{gens: map[string]*generation{}}
}

func (r *readiness) reset() {
	r.mu.Lock()
	r.gens = map[string]*generation{}
	r.current = ""
	r.mu.Unlock()
}

// start installs a fresh generation for appID and makes it the current one.
func (r *readiness) start(appID string) *generation {
	gen := &generation{launchDone: make(chan struct{}), ready: make(chan struct{})}
	r.mu.Lock()
	r.gens[appID] = gen
	r.current = appID
	r.mu.Unlock()
	return gen
}

func (r *readiness) remove(appID string) {
	r.mu.Lock()
	delete(r.gens, appID)
	if r.current == appID {
		r.current = ""
		for id := range r.gens {
			r.current = id
			break
		}
	}
	r.mu.Unlock()
}

// promote moves the generation of oldID to newID, as an in-app jump does.
func (r *readiness) promote(oldID, newID string) *generation {
	r.mu.Lock()
	defer r.mu.Unlock()
	if oldID == "" {
		oldID = r.current
	}
	gen := r.gens[oldID]
	if oldID != newID {
		delete(r.gens, oldID)
	}
	if gen != nil {
		r.gens[newID] = gen
	}
	r.current = newID
	return gen
}

func (r *readiness) channelFor(appID string) <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	if appID == "" {
		appID = r.current
	}
	if gen := r.gens[appID]; gen != nil {
		return gen.ready
	}
	return neverReady
}

func (r *readiness) isReadyFor(appID string) bool {
	select {
	case <-r.channelFor(appID):
		return true
	default:
		return false
	}
}

func (r *readiness) isReady() bool { return r.isReadyFor("") }

// markFor changes one flag of appID's launch and completes it when the flags
// say so. An empty appID selects the current launch.
func (r *readiness) markFor(appID string, change func(*generation)) {
	r.mu.Lock()
	if appID == "" {
		appID = r.current
	}
	gen := r.gens[appID]
	if gen == nil {
		r.mu.Unlock()
		return
	}
	change(gen)
	complete := gen.applet && (gen.setup || gen.cdp)
	r.mu.Unlock()
	if complete {
		gen.once.Do(func() { close(gen.ready) })
	}
}

// MarkSetup records that the debug bridge saw the active applet's context.
func (s *Session) MarkSetup() { s.ready.markFor("", func(g *generation) { g.setup = true }) }

// MarkSetupFor records that the debug bridge saw appID's context.
func (s *Session) MarkSetupFor(appID string) {
	s.ready.markFor(appID, func(g *generation) { g.setup = true })
}

// Session owns one host process and everything it starts.
type Session struct {
	cfg           Config
	cmdDir        string
	inputDir      string
	cmd           *exec.Cmd
	reader        *os.File
	stderrFile    *os.File
	stderrReader  *os.File
	stderrDone    chan struct{}
	ready         *readiness
	managersOnce  sync.Once
	managersReady chan struct{}
	loginOnce     sync.Once
	loginDone     chan struct{}
	loginErr      error
	done          chan struct{}
	reapDone      chan struct{}

	mu          sync.Mutex
	seq         uint64
	pending     map[string]chan Result
	subs        map[chan Event]struct{}
	history     []Event
	state       string
	appID       string
	activeAppID string
	exitErr     error
}

// New prepares the directories of a session without starting anything.
func New(cfg Config) (*Session, error) {
	if len(cfg.HostCommand) == 0 || cfg.RootDir == "" || cfg.RuntimeDir == "" || cfg.WorkDir == "" {
		return nil, errors.New("HostCommand, RootDir, RuntimeDir and WorkDir are required")
	}
	s := &Session{
		cfg:           cfg,
		inputDir:      filepath.Join(cfg.WorkDir, "inputs"),
		pending:       map[string]chan Result{},
		subs:          map[chan Event]struct{}{},
		state:         "created",
		managersReady: make(chan struct{}),
		loginDone:     make(chan struct{}),
		ready:         newReadiness(),
	}
	for _, dir := range []string{s.inputDir, cfg.RootDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// Start runs the host. The host, the runtime and all their children share one
// process group, so stopping the session stops everything it started.
func (s *Session) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.state != "created" {
		defer s.mu.Unlock()
		return fmt.Errorf("host is already %s", s.state)
	}
	stderrPath := filepath.Join(s.cfg.WorkDir, "host.stderr")
	stderrFile, err := os.OpenFile(stderrPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	// The library's log names the account; an older file may be wider than 0600.
	_ = stderrFile.Chmod(0o600)
	stderrReader, err := os.Open(stderrPath)
	if err != nil {
		s.mu.Unlock()
		stderrFile.Close()
		return err
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		s.mu.Unlock()
		stderrReader.Close()
		stderrFile.Close()
		return err
	}
	// A replacement host must never consume the previous process's pending
	// LAUNCH or SHUTDOWN, even after an abrupt exit.
	s.cmdDir, err = os.MkdirTemp(s.cfg.WorkDir, "cmd-*")
	if err != nil {
		s.mu.Unlock()
		reader.Close()
		writer.Close()
		stderrReader.Close()
		stderrFile.Close()
		return err
	}
	args := append([]string(nil), s.cfg.HostCommand[1:]...)
	args = append(args,
		"-root", s.cfg.RootDir,
		"-runtime", s.cfg.RuntimeDir,
		"-product-id", strconv.Itoa(s.cfg.ProductID),
		"-client-version", strconv.FormatUint(s.cfg.ClientVersion, 10),
		"-cmd-dir", s.cmdDir,
	)
	cmd := exec.Command(s.cfg.HostCommand[0], args...)
	cmd.Stdout = writer
	cmd.Stderr = stderrFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if s.cfg.Display != "" || s.cfg.DebugLib != "" || s.cfg.DebugURL != "" || s.cfg.JumpLib != "" || s.cfg.JumpTargetFile != "" || s.cfg.NoHTTPProxy {
		env := os.Environ()
		if s.cfg.NoHTTPProxy {
			env = slices.DeleteFunc(env, func(entry string) bool {
				key, _, _ := strings.Cut(entry, "=")
				return strings.EqualFold(key, "http_proxy") || strings.EqualFold(key, "https_proxy")
			})
		}
		if s.cfg.Display != "" {
			env = setEnv(env, "DISPLAY", s.cfg.Display)
		}
		for _, lib := range []string{s.cfg.DebugLib, s.cfg.JumpLib} {
			if lib == "" {
				continue
			}
			libPath := lib
			if abs, err := filepath.Abs(libPath); err == nil {
				libPath = abs
			}
			env = prependEnvUnique(env, "LD_PRELOAD", libPath, ":")
		}
		if s.cfg.DebugURL != "" {
			env = setEnv(env, "WMPF_DEBUG_URL", s.cfg.DebugURL)
		}
		if s.cfg.JumpTargetFile != "" {
			target := s.cfg.JumpTargetFile
			if abs, err := filepath.Abs(target); err == nil {
				target = abs
			}
			env = setEnv(env, "WMPF_JUMP_TARGET", target)
		}
		cmd.Env = env
	}
	s.done = make(chan struct{})
	s.reapDone = make(chan struct{})
	s.reader = reader
	s.stderrReader, s.stderrDone = stderrReader, make(chan struct{})
	if err := cmd.Start(); err != nil {
		s.state = "failed"
		s.mu.Unlock()
		_ = os.Remove(s.cmdDir)
		close(s.reapDone)
		reader.Close()
		writer.Close()
		stderrReader.Close()
		stderrFile.Close()
		return err
	}
	s.cmd, s.stderrFile, s.state = cmd, stderrFile, "running"
	s.mu.Unlock()
	// The parent keeps only the reading end: the writer is the host's and its
	// children's, so it must not keep the pipe open on this side.
	writer.Close()

	go s.readEvents(reader)
	go s.readStderr(stderrReader, s.stderrDone)
	go func() { s.exited(cmd.Wait()) }()
	go func() {
		select {
		case <-ctx.Done():
			s.stop()
		case <-s.done:
		}
	}()
	return nil
}

// readStderr follows the host's stderr file as it grows. WeChatAppEx writes
// the AppID of applet lifecycle events there as a length-prefixed binary
// string on the line after "data = ", while wmpfhost's stdout callback only
// carries the event name. This is the Linux counterpart of the Windows
// observer's runtimeInfo appid events.
func (s *Session) readStderr(file *os.File, done <-chan struct{}) {
	buf := make([]byte, 4096)
	pending := ""
	kind := ""
	for {
		n, err := file.Read(buf)
		if n > 0 {
			pending += string(buf[:n])
			for {
				i := strings.IndexByte(pending, '\n')
				if i < 0 {
					break
				}
				line := pending[:i]
				pending = pending[i+1:]
				s.consumeStderrLine(line, &kind)
			}
		}
		if err == nil {
			continue
		}
		if errors.Is(err, io.EOF) {
			select {
			case <-done:
				return
			case <-time.After(100 * time.Millisecond):
				continue
			}
		}
		select {
		case <-done:
		default:
		}
		return
	}
}

func (s *Session) consumeStderrLine(line string, kind *string) {
	name := ""
	switch {
	case strings.Contains(line, "OnAppletShowStateChangedEvent, data ="):
		name = "show"
	case strings.Contains(line, "OnAppletOpeningEvent, data ="):
		name = "open"
	case strings.Contains(line, "OnAppletClosedEvent, data ="):
		name = "closed"
	}
	if name != "" {
		*kind = name
	}
	id := eventAppIDPattern.FindString(line)
	if id == "" {
		if name == "" && *kind != "" && len(line) > 0 && !strings.HasPrefix(line, "[lib") {
			*kind = ""
		}
		return
	}
	if *kind == "closed" {
		s.setActiveAppID(id, false)
	} else {
		s.setActiveAppID(id, true)
	}
	*kind = ""
}

func (s *Session) setActiveAppID(id string, active bool) {
	s.mu.Lock()
	if active {
		s.activeAppID = id
	} else if s.activeAppID == id {
		s.activeAppID = ""
	}
	s.mu.Unlock()
}

// ActiveAppID reports the applet currently rendered by the host, as observed
// from native lifecycle events. It may be empty before the first show event.
func (s *Session) ActiveAppID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeAppID
}

// WaitActiveFor waits until appID is the host's active applet, the host exits
// or ctx ends. Two-hop uses it before falling back to CDP inspection.
func (s *Session) WaitActiveFor(ctx context.Context, appID string) error {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if s.ActiveAppID() == appID {
			return nil
		}
		select {
		case <-s.done:
			return fmt.Errorf("%w before applet %s became active", ErrHostExited, appID)
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (s *Session) readEvents(reader *os.File) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), maxEventLine)
	for scanner.Scan() {
		select {
		case <-s.done:
			return
		default:
		}
		s.handle(scanner.Text())
	}
}

func (s *Session) handle(line string) {
	event := Event{Time: time.Now()}
	if err := json.Unmarshal([]byte(line), &event); err != nil {
		event = Event{Time: time.Now(), Name: "stdout", Text: line}
	}
	event = maskAccount(event)
	switch event.Name {
	case "command":
		s.mu.Lock()
		answer := s.pending[event.Req]
		delete(s.pending, event.Req)
		s.mu.Unlock()
		if answer != nil {
			answer <- Result{Accepted: event.Accepted, Code: event.Code, Error: event.Error}
		}
	case "applet":
		if event.Kind == "third_app_login" || event.Kind == "auto_login" {
			s.loginOnce.Do(func() {
				if event.Code != 0 {
					s.loginErr = fmt.Errorf("%w: code %d", ErrLoginRefused, event.Code)
				}
				close(s.loginDone)
			})
		}
		s.mu.Lock()
		if event.Kind == "applet_event" && event.AppID != "" {
			s.ready.markFor(event.AppID, func(g *generation) {
				g.launchOnce.Do(func() {
					g.launchCode = event.Code
					g.applet = event.Code == 0
					close(g.launchDone)
				})
			})
		}
		s.mu.Unlock()
	case "ready":
		s.managersOnce.Do(func() { close(s.managersReady) })
	}
	s.publish(event)
}

// publishLocked records an event and hands it to every subscriber; s.mu is held.
func (s *Session) publishLocked(event Event) {
	s.history = append(s.history, event)
	if len(s.history) > historyLimit {
		s.history = s.history[len(s.history)-historyLimit:]
	}
	for sub := range s.subs {
		select {
		case sub <- event:
		default: // a slow subscriber misses this event rather than stalling the host
		}
	}
}

func (s *Session) publish(event Event) {
	s.mu.Lock()
	s.publishLocked(event)
	s.mu.Unlock()
}

// exited runs when the host process ended; err is what Wait returned. The exit
// event is recorded before Done closes, so whoever sees Done closed also sees it.
func (s *Session) exited(err error) {
	text := ""
	if err != nil {
		text = err.Error()
	}
	s.mu.Lock()
	if s.state == "running" || s.state == "stopping" {
		s.state = "exited"
	}
	s.appID = ""
	s.activeAppID = ""
	s.ready.reset()
	s.exitErr = err
	s.pending = map[string]chan Result{}
	s.publishLocked(Event{Time: time.Now(), Name: "host.exited", Error: text})
	go func() {
		reap(s.cfg.RootDir)
		_ = os.RemoveAll(s.cmdDir)
		close(s.reapDone)
	}()
	close(s.done)
	if s.stderrDone != nil {
		close(s.stderrDone)
	}
	if s.stderrReader != nil {
		s.stderrReader.Close()
	}
	s.reader.Close()
	s.stderrFile.Close()
	s.mu.Unlock()
}

// stop signals the host's process group and waits for it: SIGTERM, and SIGKILL
// after the grace period.
func (s *Session) stop() {
	select {
	case <-s.done:
		return
	default:
	}
	s.mu.Lock()
	if s.cmd == nil {
		s.mu.Unlock()
		return
	}
	if s.state == "running" {
		s.state = "stopping"
	}
	pgid := s.cmd.Process.Pid
	s.mu.Unlock()
	syscall.Kill(-pgid, syscall.SIGTERM)
	timer := time.NewTimer(stopGrace)
	defer timer.Stop()
	select {
	case <-s.done:
		return
	case <-timer.C:
	}
	syscall.Kill(-pgid, syscall.SIGKILL)
	<-s.done
}

func newRequestID() (string, error) {
	var key [8]byte
	if _, err := rand.Read(key[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(key[:]), nil
}

// send writes one command file and waits for the host's answer. prepare receives
// the request id and returns the command's extra lines.
func (s *Session) send(ctx context.Context, verb string, prepare func(req string) ([]string, error)) (Result, error) {
	req, err := newRequestID()
	if err != nil {
		return Result{}, err
	}
	lines := []string{verb, req}
	if prepare != nil {
		extra, err := prepare(req)
		if err != nil {
			return Result{}, err
		}
		lines = append(lines, extra...)
	}
	answer := make(chan Result, 1)
	s.mu.Lock()
	if s.state != "running" {
		err := fmt.Errorf("host is %s", s.state)
		s.mu.Unlock()
		return Result{}, err
	}
	s.seq++
	seq := s.seq
	s.pending[req] = answer
	s.mu.Unlock()
	if _, err := writeCommand(s.cmdDir, seq, req, lines...); err != nil {
		s.mu.Lock()
		delete(s.pending, req)
		s.mu.Unlock()
		return Result{}, err
	}
	select {
	case result := <-answer:
		return result, nil
	case <-s.done:
		return Result{}, fmt.Errorf("%w before answering %s: %w", ErrHostExited, verb, s.exitErr)
	case <-ctx.Done():
		s.mu.Lock()
		delete(s.pending, req)
		s.mu.Unlock()
		return Result{}, ctx.Err()
	}
}

func (s *Session) awaitManagers(ctx context.Context) error {
	s.mu.Lock()
	running := s.state == "running"
	s.mu.Unlock()
	if !running {
		return fmt.Errorf("host is %s", s.state)
	}
	select {
	case <-s.managersReady:
		return nil
	case <-s.done:
		return fmt.Errorf("%w before its managers were ready: %w", ErrHostExited, s.exitErr)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// DefaultLoginTimeout bounds the wait for the host's login call: the host
// leaves GetUserInfo nine seconds before it, and the runtime answers within
// a minute.
const DefaultLoginTimeout = 90 * time.Second

// DiscoverDebugLib looks for libwmpf_debug.so through WMPF_DEBUG_LIB or
// alongside hostPath and returns its absolute path if present.
func DiscoverDebugLib(hostPath string) string {
	candidates := []string{}
	if env := strings.TrimSpace(os.Getenv("WMPF_DEBUG_LIB")); env != "" {
		candidates = append(candidates, env)
	}
	if hostPath != "" {
		candidates = append(candidates, filepath.Join(filepath.Dir(hostPath), "libwmpf_debug.so"))
	}
	for _, candidate := range candidates {
		info, err := os.Stat(candidate)
		if err != nil || info.IsDir() {
			continue
		}
		if abs, err := filepath.Abs(candidate); err == nil {
			return abs
		}
		return candidate
	}
	return ""
}

// DiscoverJumpLib looks for libwmpf_jump.so beside hostPath or in the build
// directory next to the checkout, and returns its absolute path if present.
func DiscoverJumpLib(hostPath string) string {
	candidates := []string{}
	if env := strings.TrimSpace(os.Getenv("WMPF_JUMP_LIB")); env != "" {
		candidates = append(candidates, env)
	}
	if hostPath != "" {
		candidates = append(candidates,
			filepath.Join(filepath.Dir(hostPath), "libwmpf_jump.so"),
			filepath.Join(filepath.Dir(hostPath), "..", "build", "libwmpf_jump.so"),
		)
	}
	if wd, err := os.Getwd(); err == nil {
		candidates = append(candidates, filepath.Join(wd, "build", "libwmpf_jump.so"), filepath.Join(wd, "host", "libwmpf_jump.so"))
	}
	for _, candidate := range candidates {
		if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
			if abs, err := filepath.Abs(candidate); err == nil {
				return abs
			}
			return candidate
		}
	}
	return ""
}

// AbandonApplet forgets a launch whose applet never started (for example a
// launch callback that failed), without sending CLOSE to the host.
func (s *Session) AbandonApplet(appID string) {
	s.mu.Lock()
	s.ready.remove(appID)
	if s.activeAppID == appID {
		s.activeAppID = ""
	}
	if s.appID == appID {
		s.ready.mu.Lock()
		s.appID = s.ready.current
		s.ready.mu.Unlock()
	}
	s.mu.Unlock()
}

// PromoteAppID records that an in-app jump made appID the active applet.
// The current launch's readiness stays valid; only the visible AppID changes.
func (s *Session) PromoteAppID(appID string) {
	s.mu.Lock()
	old := s.appID
	s.appID = appID
	s.activeAppID = appID
	gen := s.ready.promote(old, appID)
	if gen != nil {
		s.ready.markFor(appID, func(g *generation) {
			g.applet = true
			g.launchOnce.Do(func() {
				g.launchCode = 0
				close(g.launchDone)
			})
		})
	}
	s.mu.Unlock()
}

// HasLoginFlag reports whether args already ask wmpfhost to perform a login.
func HasLoginFlag(args []string) bool {
	for _, arg := range args {
		name, _, _ := strings.Cut(arg, "=")
		switch name {
		case "-auto-login", "--auto-login", "-login-buffer", "--login-buffer":
			return true
		}
	}
	return false
}

// HostLoginDisabled applies to native host startup, not explicit workbench
// account management. Reject conflicting flags instead of silently ignoring them.
func HostLoginDisabled(auto bool, accountID string, args []string) (bool, error) {
	if os.Getenv("WMPF_NO_LOGIN") != "1" {
		return false, nil
	}
	if auto || accountID != "" || HasLoginFlag(args) {
		return true, errors.New("WMPF_NO_LOGIN=1 conflicts with host login options")
	}
	return true, nil
}

func setEnv(env []string, key, value string) []string {
	prefix := key + "="
	for i, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			env[i] = prefix + value
			return env
		}
	}
	return append(env, prefix+value)
}

func prependEnv(env []string, key, value, sep string) []string {
	prefix := key + "="
	for i, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			current := entry[len(prefix):]
			if current == "" {
				env[i] = prefix + value
			} else {
				env[i] = prefix + value + sep + current
			}
			return env
		}
	}
	return append(env, prefix+value)
}

func prependEnvUnique(env []string, key, value, sep string) []string {
	prefix := key + "="
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			for _, part := range strings.Split(entry[len(prefix):], sep) {
				if part == value {
					return env
				}
			}
		}
	}
	return prependEnv(env, key, value, sep)
}

// WaitLogin lets online callers defer requesting a timestamped launch config
// until the host has completed its configured login.
func (s *Session) WaitLogin(ctx context.Context) error {
	if s.cfg.LoginTimeout <= 0 {
		return nil
	}
	select {
	case <-s.loginDone:
		return s.loginErr
	default:
	}
	timer := time.NewTimer(s.cfg.LoginTimeout)
	defer timer.Stop()
	select {
	case <-s.loginDone:
		return s.loginErr
	case <-s.done:
		return fmt.Errorf("%w before its login finished: %w", ErrHostExited, s.exitErr)
	case <-timer.C:
		return fmt.Errorf("the host reported no login result within %s", s.cfg.LoginTimeout)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Launch asks the host to start appID with launchConfig, the bytes the host's
// LaunchApplet takes.
func (s *Session) Launch(ctx context.Context, appID string, launchConfig []byte) (Result, error) {
	if err := s.awaitManagers(ctx); err != nil {
		return Result{}, err
	}
	if err := s.WaitLogin(ctx); err != nil {
		return Result{}, err
	}
	s.mu.Lock()
	s.appID = appID
	s.activeAppID = appID
	s.ready.start(appID)
	s.mu.Unlock()
	return s.send(ctx, "LAUNCH", func(req string) ([]string, error) {
		path := filepath.Join(s.inputDir, req+".bin")
		if err := os.WriteFile(path, launchConfig, 0o600); err != nil {
			return nil, err
		}
		return []string{appID, path}, nil
	})
}

// CloseApplet asks the host to close appID.
func (s *Session) CloseApplet(ctx context.Context, appID string) (Result, error) {
	result, err := s.send(ctx, "CLOSE", func(string) ([]string, error) { return []string{appID}, nil })
	if err == nil && result.Accepted && result.Code == 0 {
		s.mu.Lock()
		s.ready.remove(appID)
		if s.activeAppID == appID {
			s.activeAppID = ""
		}
		if s.appID == appID {
			s.ready.mu.Lock()
			s.appID = s.ready.current
			s.ready.mu.Unlock()
		}
		s.mu.Unlock()
	}
	return result, err
}

// Shutdown asks the host to exit and waits for it; a host that does not exit
// within the grace period is signalled.
func (s *Session) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	started := s.state != "created"
	s.mu.Unlock()
	if !started {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, stopGrace)
	defer cancel()
	_, _ = s.send(ctx, "SHUTDOWN", nil)
	select {
	case <-s.done:
	case <-ctx.Done():
		s.stop()
	}
	<-s.reapDone
	return nil
}

// Done is closed when the host process ended.
func (s *Session) Done() <-chan struct{} { return s.done }

// LaunchError is the target applet's native result, distinct from a command
// rejection, a login failure or a timeout.
type LaunchError struct {
	Code int
}

func (e *LaunchError) Error() string {
	switch e.Code {
	case 101:
		return "applet launch failed: code 101 (kNotLoggedIn): the host is not logged in"
	case 200:
		return "applet launch failed: code 200 (kHostUnexpectedMojoBroken): the host lost its runtime connection"
	case 301:
		return "applet launch failed: code 301 (kForbiddenWithOpenUrl): this host cannot open the mini program; open it in WeChat"
	}
	return fmt.Sprintf("applet launch failed: code %d", e.Code)
}

// InvalidatesSession distinguishes lost host state from a target-specific refusal.
func (e *LaunchError) InvalidatesSession() bool {
	return e.Code == 101 || e.Code == 200
}

// WaitStarted waits for the active applet's native launch result. A command
// acknowledgement alone does not establish startup. No debug bridge is needed.
func (s *Session) WaitStarted(ctx context.Context) error {
	s.mu.Lock()
	appID := s.appID
	s.mu.Unlock()
	return s.WaitStartedFor(ctx, appID)
}

// WaitStartedFor waits for appID's native launch result.
func (s *Session) WaitStartedFor(ctx context.Context, appID string) error {
	s.ready.mu.Lock()
	g := s.ready.gens[appID]
	s.ready.mu.Unlock()
	if g == nil {
		return fmt.Errorf("applet %s was not launched", appID)
	}
	select {
	case <-g.launchDone:
		if g.launchCode != 0 {
			return &LaunchError{Code: g.launchCode}
		}
		return nil
	case <-s.done:
		return fmt.Errorf("%w before applet startup", ErrHostExited)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Ready is closed when the active launch is debuggable.
func (s *Session) Ready() <-chan struct{} { return s.ready.channelFor("") }

// ReadyFor is closed when appID's launch is debuggable.
func (s *Session) ReadyFor(appID string) <-chan struct{} { return s.ready.channelFor(appID) }

// WaitReady blocks until the active launch is debuggable, the host exits or
// ctx ends. While waiting it polls the configured CDP probe.
func (s *Session) WaitReady(ctx context.Context) error {
	s.mu.Lock()
	appID := s.appID
	s.mu.Unlock()
	return s.WaitReadyFor(ctx, appID)
}

// WaitReadyFor blocks until appID's launch is debuggable.
func (s *Session) WaitReadyFor(ctx context.Context, appID string) error {
	if s.ready.channelFor(appID) == neverReady {
		return fmt.Errorf("applet %s was not launched", appID)
	}
	ticker := time.NewTicker(probeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.ready.channelFor(appID):
			return nil
		case <-s.done:
			return fmt.Errorf("%w before the applet was ready: %w", ErrHostExited, s.exitErr)
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			var cdp bool
			if probe := s.cfg.CDPProbeApplet; probe != nil {
				cdp = probe(ctx, appID)
			} else if probe := s.cfg.CDPProbe; probe != nil {
				cdp = probe(ctx)
			}
			if cdp {
				s.ready.markFor(appID, func(g *generation) { g.cdp = true })
			}
		}
	}
}

// Subscribe returns a channel that receives every later event and a function
// that ends the subscription.
func (s *Session) Subscribe() (<-chan Event, func()) {
	sub := make(chan Event, subscriberSize)
	s.mu.Lock()
	s.subs[sub] = struct{}{}
	s.mu.Unlock()
	cancel := func() {
		s.mu.Lock()
		delete(s.subs, sub)
		s.mu.Unlock()
	}
	return sub, cancel
}

// Status returns a snapshot of the active applet of the session.
func (s *Session) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.statusLocked(s.appID)
}

// StatusOf returns a snapshot of one applet of the session.
func (s *Session) StatusOf(appID string) Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.statusLocked(appID)
}

// AnyStarted reports whether any applet of the session is still started.
func (s *Session) AnyStarted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != "running" {
		return false
	}
	s.ready.mu.Lock()
	defer s.ready.mu.Unlock()
	for _, gen := range s.ready.gens {
		if gen.applet {
			return true
		}
	}
	return false
}

func (s *Session) statusLocked(appID string) Status {
	pid := 0
	if s.cmd != nil {
		pid = s.cmd.Process.Pid
	}
	s.ready.mu.Lock()
	gen := s.ready.gens[appID]
	if appID == "" {
		gen = s.ready.gens[s.ready.current]
	}
	started := gen != nil && gen.applet && s.state == "running"
	ready := false
	if started {
		select {
		case <-gen.ready:
			ready = true
		default:
		}
	}
	s.ready.mu.Unlock()
	var active string
	if started {
		active = appID
		if active == "" {
			s.ready.mu.Lock()
			active = s.ready.current
			s.ready.mu.Unlock()
		}
	}
	return Status{
		State:      s.state,
		PID:        pid,
		AppID:      active,
		Started:    started,
		Ready:      ready,
		LastEvents: append([]Event(nil), s.history...),
	}
}

// eventAppIDPattern matches the length-prefixed AppID that WeChatAppEx writes
// to host.stderr with applet lifecycle events. The Linux host callback exposes
// only the event name on stdout, so stderr is the reliable active-app source.
var eventAppIDPattern = regexp.MustCompile(`wx[0-9a-f]{16}`)

// accountDigits matches runs of five or more digits: an account number is
// long, and the lines that carry it also hold short numbers that stay readable.
var accountDigits = regexp.MustCompile(`[0-9]{5,}`)

// loginEventKinds are the host events whose message repeats the login answer,
// which names the account by its number.
var loginEventKinds = map[string]bool{"get_user_info": true, "third_app_login": true, "auto_login": true}

// maskAccount blanks the account number in the lines that carry it before an
// event is recorded or forwarded: what the host could not parse (the library
// writes to its stdout too) and the login events.
func maskAccount(event Event) Event {
	if event.Name == "stdout" {
		event.Text = accountDigits.ReplaceAllStringFunc(event.Text, maskRun)
	} else if loginEventKinds[event.Kind] {
		event.Message = accountDigits.ReplaceAllStringFunc(event.Message, maskRun)
	}
	return event
}

func maskRun(digits string) string {
	return strings.Repeat("*", len(digits))
}
