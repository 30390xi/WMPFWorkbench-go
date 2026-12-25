//go:build unix

package session

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func newSession(t *testing.T, extra ...string) *Session {
	t.Helper()
	command := append([]string{"python3", "testdata/fakehost.py"}, extra...)
	session, err := New(Config{
		HostCommand:   command,
		RootDir:       filepath.Join(t.TempDir(), "root"),
		RuntimeDir:    t.TempDir(),
		ClientVersion: 1,
		WorkDir:       filepath.Join(t.TempDir(), "work"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), stopGrace+2*time.Second)
		defer cancel()
		session.Shutdown(ctx)
	})
	if err := session.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return session
}

func awaitManagers(t *testing.T, session *Session) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := session.awaitManagers(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestHostHTTPProxyIsolation(t *testing.T) {
	for _, key := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy"} {
		t.Setenv(key, "http://proxy.invalid")
	}
	t.Setenv("NO_PROXY", "localhost")
	for _, omit := range []bool{false, true} {
		dir := t.TempDir()
		probe := `import os,sys
keys = ('HTTP_PROXY', 'http_proxy', 'HTTPS_PROXY', 'https_proxy')
assert os.environ['NO_PROXY'] == 'localhost' and os.environ['DISPLAY'] == ':123'
assert all(k not in os.environ for k in keys) if sys.argv[1] == 'omit' else all(os.environ[k] == 'http://proxy.invalid' for k in keys)
os.execv(sys.executable, [sys.executable, 'testdata/fakehost.py', *sys.argv[2:]])`
		mode := "inherit"
		if omit {
			mode = "omit"
		}
		s, err := New(Config{
			HostCommand: []string{"python3", "-c", probe, mode},
			RootDir:     filepath.Join(dir, "root"), RuntimeDir: dir, WorkDir: dir,
			Display: ":123", NoHTTPProxy: omit,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		awaitManagers(t, s)
		if err := s.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		if os.Getenv("HTTPS_PROXY") != "http://proxy.invalid" {
			t.Fatal("host environment changed parent HTTPS proxy")
		}
	}
}

func TestJumpHelperEnvironmentAndPromoteAppID(t *testing.T) {
	dir := t.TempDir()
	jumpLib := filepath.Join(dir, "libwmpf_jump.so")
	debugLib := filepath.Join(dir, "libwmpf_debug.so")
	if err := os.WriteFile(jumpLib, []byte("dummy"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(debugLib, []byte("dummy"), 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "jump-target.txt")
	probe := `import os,sys
preload = os.environ.get("LD_PRELOAD", "")
assert sys.argv[1] in preload and sys.argv[2] in preload, preload
assert os.environ.get("WMPF_JUMP_TARGET") == sys.argv[3], os.environ.get("WMPF_JUMP_TARGET")
os.execv(sys.executable, [sys.executable, "testdata/fakehost.py", *sys.argv[4:]])`
	s, err := New(Config{
		HostCommand:    []string{"python3", "-c", probe, jumpLib, debugLib, target},
		RootDir:        filepath.Join(dir, "root"),
		RuntimeDir:     dir,
		ClientVersion:  1,
		WorkDir:        filepath.Join(dir, "work"),
		JumpLib:        jumpLib,
		DebugLib:       debugLib,
		JumpTargetFile: target,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	awaitManagers(t, s)
	const first = "wx1234567890abcdef"
	const second = "wx0000000000000000"
	if _, err := s.Launch(t.Context(), first, []byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := s.WaitStarted(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.PromoteAppID(second)
	status := s.Status()
	if !status.Started || status.AppID != second {
		t.Fatalf("promoted status = %+v", status)
	}
	if err := s.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestNativeStartupIsIndependentOfDebugReadiness(t *testing.T) {
	s := newSession(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const id = "wx1234567890abcdef"
	if _, err := s.Launch(ctx, id, []byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := s.WaitStarted(ctx); err != nil {
		t.Fatal(err)
	}
	if status := s.Status(); !status.Started || status.Ready || status.AppID != id {
		t.Fatalf("native startup status = %+v", status)
	}
	// The host accepts the command, then reports the invalid empty config.
	result, err := s.Launch(ctx, id, nil)
	if err != nil || !result.Accepted {
		t.Fatalf("command not accepted: %v, %v", result, err)
	}
	if err := s.WaitStarted(ctx); err == nil || err.Error() != "applet launch failed: code 2" {
		t.Fatalf("second launch reused the first startup result or timed out: %v", err)
	}
	if status := s.Status(); status.Started || status.Ready || status.AppID != "" {
		t.Fatalf("failed launch retained active state: %+v", status)
	}
}

func TestLaunchBecomesReadyThroughSetupAndCDP(t *testing.T) {
	session := newSession(t)
	awaitManagers(t, session)

	// Another applet's event and non-JSON output must not complete this launch.
	if session.ready.isReady() {
		t.Fatal("ready before the launch")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	result, err := session.Launch(ctx, "wx1234567890abcdef", []byte{0x0a, 0x03, 0x61, 0x62, 0x63})
	if err != nil || !result.Accepted || result.Code != 0 {
		t.Fatalf("Launch = %+v, %v", result, err)
	}
	waitCtx, stopWait := context.WithTimeout(context.Background(), 10*time.Second)
	defer stopWait()
	go func() {
		time.Sleep(100 * time.Millisecond)
		session.MarkSetup()
	}()
	if err := session.WaitReady(waitCtx); err != nil {
		t.Fatal(err)
	}
	if status := session.Status(); !status.Ready || status.AppID != "wx1234567890abcdef" {
		t.Fatalf("Status = %+v", status)
	}

	// A new launch starts a new readiness generation.
	session.ready.reset()
	if session.ready.isReady() {
		t.Fatal("still ready after a new launch")
	}
}

func TestLaunchBecomesReadyThroughCDPProbeOnly(t *testing.T) {
	session := newSession(t)
	awaitManagers(t, session)
	probes := 0
	session.cfg.CDPProbe = func(context.Context) bool {
		probes++
		return probes >= 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := session.Launch(ctx, "wx1234567890abcdef", []byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := session.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	if probes < 2 {
		t.Fatalf("CDP probe ran %d times", probes)
	}
}

func TestLaunchFailsWhenHostExits(t *testing.T) {
	session := newSession(t, "-exit-on-launch")
	awaitManagers(t, session)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := session.Launch(ctx, "wx1234567890abcdef", []byte{1})
	if !errors.Is(err, ErrHostExited) {
		t.Fatalf("Launch error = %v, want a host exit", err)
	}
	select {
	case <-session.Done():
	case <-ctx.Done():
		t.Fatal("session not done after the host exited")
	}
	if status := session.Status(); status.State != "exited" {
		t.Fatalf("State = %q", status.State)
	}
}

func TestShutdownStopsTheHostAndKeepsInputs(t *testing.T) {
	session := newSession(t)
	awaitManagers(t, session)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := session.Launch(ctx, "wx1234567890abcdef", []byte{9, 9}); err != nil {
		t.Fatal(err)
	}
	session.MarkSetup()
	if err := session.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	if err := session.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-session.Done():
	case <-ctx.Done():
		t.Fatal("host still running after Shutdown")
	}
	status := session.Status()
	if status.State != "exited" || status.Started || status.Ready || status.AppID != "" {
		t.Fatalf("shutdown status = %+v", status)
	}
	last := status.LastEvents[len(status.LastEvents)-1]
	if last.Name != "host.exited" || last.Error != "" {
		t.Fatalf("last event = %+v, want a clean host.exited", last)
	}
	seen := map[string]int{}
	for _, event := range status.LastEvents {
		seen[event.Name]++
	}
	for _, name := range []string{"ready", "command", "applet", "stdout", "exit", "host.exited"} {
		if seen[name] == 0 {
			t.Errorf("no %q event recorded", name)
		}
	}
	inputs, err := os.ReadDir(session.inputDir)
	if err != nil || len(inputs) != 1 {
		t.Fatalf("launch inputs = %v, %v", inputs, err)
	}
	if data, err := os.ReadFile(filepath.Join(session.inputDir, inputs[0].Name())); err != nil || data[0] != 9 {
		t.Fatalf("launch input = %v, %v", data, err)
	}
}

func TestShutdownReapsProcessesOutsideTheGroup(t *testing.T) {
	session := newSession(t, "-daemon")
	awaitManagers(t, session)
	// The daemon double-forked into its own session, so no group signal reaches it.
	deadline := time.Now().Add(10 * time.Second)
	for len(marked(markers(session.cfg.RootDir))) != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("daemon not started: %v", marked(markers(session.cfg.RootDir)))
		}
		time.Sleep(50 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := session.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if pids := marked(markers(session.cfg.RootDir)); len(pids) != 0 {
		t.Fatalf("processes left behind after Shutdown: %v", pids)
	}
}

func TestLaunchWaitsForLoginAndFailsOnRefusedLogin(t *testing.T) {
	startWith := func(extra ...string) *Session {
		s, err := New(Config{
			HostCommand:   append([]string{"python3", "testdata/fakehost.py"}, extra...),
			RootDir:       filepath.Join(t.TempDir(), "root"),
			RuntimeDir:    t.TempDir(),
			ClientVersion: 1,
			WorkDir:       filepath.Join(t.TempDir(), "work"),
			LoginTimeout:  5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), stopGrace+2*time.Second)
			defer cancel()
			s.Shutdown(ctx)
		})
		if err := s.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		return s
	}

	okSession := startWith("-login-code", "0")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := okSession.Launch(ctx, "wx1234567890abcdef", []byte{1})
	if err != nil || !res.Accepted || res.Code != 0 {
		t.Fatalf("Launch after ok login = %+v, %v", res, err)
	}

	badSession := startWith("-login-code", "1073741827")
	if _, err := badSession.Launch(ctx, "wx1234567890abcdef", []byte{1}); err == nil {
		t.Fatal("Launch succeeded after refused login")
	}
}

func TestDiscoverDebugLibUsesEnvOverride(t *testing.T) {
	dir := t.TempDir()
	hostDir := filepath.Join(dir, "host")
	if err := os.MkdirAll(hostDir, 0o700); err != nil {
		t.Fatal(err)
	}
	host := filepath.Join(hostDir, "wmpfhost")
	beside := filepath.Join(hostDir, "libwmpf_debug.so")
	override := filepath.Join(dir, "env.so")
	if err := os.WriteFile(beside, []byte("beside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(override, []byte("override"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WMPF_DEBUG_LIB", override)
	if got := DiscoverDebugLib(host); got != override {
		t.Fatalf("env override = %q, want %q", got, override)
	}
	t.Setenv("WMPF_DEBUG_LIB", "")
	if got := DiscoverDebugLib(host); got != beside {
		t.Fatalf("beside host = %q, want %q", got, beside)
	}
	if got := DiscoverDebugLib(""); got != "" {
		t.Fatalf("empty host = %q", got)
	}
}

func TestActiveAppIDFromStderrLifecycle(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Config{
		HostCommand: []string{"python3", "../testdata/fakehost.py"},
		RootDir:     filepath.Join(dir, "root"),
		RuntimeDir:  filepath.Join(dir, "runtime"),
		WorkDir:     filepath.Join(dir, "work"),
	})
	if err != nil {
		t.Fatal(err)
	}
	kind := ""
	s.consumeStderrLine("[lib 4 applet_manager_v3.cc:166] SendAppletEventInternal, not impl OnAppletShowStateChangedEvent, data = ", &kind)
	s.consumeStderrLine("\x12wx1234567890abcdef\x06normal", &kind)
	if got := s.ActiveAppID(); got != "wx1234567890abcdef" {
		t.Fatalf("active appid after show = %q", got)
	}
	s.consumeStderrLine("[lib 4 applet_manager_v3.cc:166] SendAppletEventInternal, not impl OnAppletClosedEvent, data = ", &kind)
	s.consumeStderrLine("\x12wx1234567890abcdef", &kind)
	if got := s.ActiveAppID(); got != "" {
		t.Fatalf("active appid after close = %q", got)
	}
}
