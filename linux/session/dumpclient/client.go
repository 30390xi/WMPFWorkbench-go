// Package dumpclient is the Go-side client for the wxapkg-dump sidecar.
// The sidecar owns login and package download; account.json stays under
// WXAPKG_REMOTE_HOME and is never rewritten by this package.
package dumpclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	reDownload    = regexp.MustCompile(`downloading package (\d+)/(\d+):\s*(.+)$`)
	reReconstruct = regexp.MustCompile(`reconstructing (\d+)/(\d+):\s*(.+)$`)
	reDownloaded  = regexp.MustCompile(`downloaded (\d+)/(\d+) package\(s\)`)
	reUnpackFiles = regexp.MustCompile(`unpack finished: (\d+) file\(s\)`)
)

const (
	defaultBase       = "http://127.0.0.1:8788"
	healthPath        = "/api/health"
	capabilitiesPath  = "/api/capabilities"
	statusPath        = "/api/ilink/status"
	launchContextPath  = "/api/ilink/account/launch-context"
	launchLeasePath    = "/api/ilink/account/launch-lease"
	launchLeaseRedeem  = "/api/ilink/account/launch-lease/redeem"
	keepAlivePath     = "/api/ilink/account/keepalive"
	loginQRPath       = "/api/ilink/login/qr"
	loginCheck        = "/api/ilink/login/check"
	channelsPath      = "/api/ilink/channels"
	accountsPath      = "/api/ilink/accounts"
	selectPath        = "/api/ilink/account/select"
	downloadPath      = "/api/ilink/download"
	eventsPath        = "/api/events"
)

// Options configures one sidecar connection and optional owned process.
type Options struct {
	BaseURL    string
	ExePath    string
	Workspace  string
	RemoteHome string
	AdminKey   string
	AutoStart  bool
	ManagedDir string
	Logf       func(string, ...any)
}

// Client talks to one wxapkg-dump sidecar.
type Client struct {
	opts     Options
	http     *http.Client
	mu       sync.Mutex
	cmd      *exec.Cmd
	searched []string
}

// Envelope is the common response shape of the sidecar HTTP API.
type Envelope struct {
	OK       bool            `json:"ok"`
	Command  string          `json:"command"`
	Version  string          `json:"version"`
	Protocol int             `json:"protocol"`
	Data     json.RawMessage `json:"data"`
	Error    *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Hint    string `json:"hint"`
	} `json:"error"`
}

// Capabilities describes the account service contract exposed by wx-dump.
type Capabilities struct {
	APIVersion   string `json:"apiVersion"`
	AccountOwner string `json:"accountOwner"`
	Capabilities struct {
		Accounts      bool `json:"accounts"`
		Login         bool `json:"login"`
		LoginCallback bool `json:"loginCallback"`
		Keepalive     bool `json:"keepalive"`
		AccountHealth bool `json:"accountHealth"`
		LaunchLease   bool `json:"launchLease"`
		Search        bool `json:"search"`
		Export        bool `json:"export"`
		Events        bool `json:"events"`
	} `json:"capabilities"`
	Version string `json:"version"`
}

// AccountView is one account row reported by the sidecar.
type AccountView struct {
	NickName     string `json:"nickName"`
	Avatar       string `json:"avatar"`
	Status       string `json:"status"`
	StatusEn     string `json:"statusEn"`
	Online       bool   `json:"online"`
	OpenID       string `json:"openid"`
	Provider     string `json:"provider"`
	ProviderName string `json:"providerName"`
	Identity     string `json:"identity"`
	LastRefresh  int64  `json:"lastRefreshAt"`
	UpdatedAt    int64  `json:"updatedAt"`
	Current      bool   `json:"current"`
}

// Ref returns the channel-scoped identity or the openid for older sidecars.
func (a AccountView) Ref() string {
	if ref := strings.TrimSpace(a.Identity); ref != "" {
		return ref
	}
	return a.OpenID
}

// ChannelOption is one login channel the sidecar supports.
type ChannelOption struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Available bool   `json:"available"`
	Default   bool   `json:"default"`
}

// SearchScope binds a cache entry to one selection, including a switch away
// and back. An unavailable or older sidecar disables caching, not searching.
func (c *Client) SearchScope(ctx context.Context) string {
	if c == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	status, err := c.Status(ctx)
	selected := status.Account
	if err != nil || selected == nil || !selected.Current || !selected.Online || selected.Provider != "pcmgr" || strings.TrimSpace(selected.Identity) == "" {
		return ""
	}
	revision := status.SelectionRevision
	if len(revision) != 32 || strings.Trim(revision, "0123456789abcdef") != "" {
		return ""
	}
	for _, row := range status.Accounts {
		if row.Current && (row.Provider != selected.Provider || row.Identity != selected.Identity || !row.Online) {
			return ""
		}
	}
	return "selection:" + revision
}

// Capabilities reads the stable service capability contract.
func (c *Client) Capabilities(ctx context.Context) (Capabilities, error) {
	var out Capabilities
	err := c.do(ctx, http.MethodGet, capabilitiesPath, nil, &out)
	return out, err
}

// LaunchContext is the selected account context obtained from wx-dump.
type LaunchContext struct {
	Identity          string         `json:"identity"`
	Provider          string         `json:"provider"`
	SelectionRevision string         `json:"selectionRevision"`
	ExpiresAt         int64          `json:"expiresAt"`
	Account           map[string]any `json:"account"`
}

// LaunchContext obtains the selected account context from the service.
func (c *Client) LaunchContext(ctx context.Context) (LaunchContext, error) {
	var out LaunchContext
	err := c.do(ctx, http.MethodGet, launchContextPath, nil, &out)
	return out, err
}

// LaunchLease is a short-lived, one-time launch ticket issued by wx-dump.
// It is bound to the current selection revision and consumed on first redeem.
type LaunchLease struct {
	Lease             string `json:"lease"`
	Identity          string `json:"identity"`
	Provider          string `json:"provider"`
	SelectionRevision string `json:"selectionRevision"`
	ExpiresAt         int64  `json:"expiresAt"`
}

// RequestLaunchLease issues a one-time launch lease for the selected account.
func (c *Client) RequestLaunchLease(ctx context.Context) (LaunchLease, error) {
	var out LaunchLease
	err := c.do(ctx, http.MethodGet, launchLeasePath, nil, &out)
	return out, err
}

// RedeemLaunchLease consumes a launch lease and returns the launch context.
func (c *Client) RedeemLaunchLease(ctx context.Context, token string) (LaunchContext, error) {
	var out LaunchContext
	err := c.do(ctx, http.MethodPost, launchLeaseRedeem, map[string]any{"token": token}, &out)
	return out, err
}

// AcquireLaunchLease requests and redeems a one-time lease. Sidecars that
// predate the lease endpoints fall back to the non-consuming launch-context
// endpoint; no local account file is ever consulted here.
func (c *Client) AcquireLaunchLease(ctx context.Context) (LaunchContext, error) {
	lease, err := c.RequestLaunchLease(ctx)
	if err != nil {
		if legacy, legacyErr := c.LaunchContext(ctx); legacyErr == nil {
			return legacy, nil
		}
		return LaunchContext{}, err
	}
	return c.RedeemLaunchLease(ctx, lease.Lease)
}

// LeaseAccount requests and redeems a lease for callers that need the selected
// account snapshot and its selection revision together.
func (c *Client) LeaseAccount(ctx context.Context) (map[string]any, string, error) {
	context, err := c.AcquireLaunchLease(ctx)
	if err != nil {
		return nil, "", err
	}
	return context.Account, context.SelectionRevision, nil
}

// SelectedAccountKey returns the selected account identity from public status
// without consuming a launch lease. It is used for host-reuse comparisons.
func (c *Client) SelectedAccountKey(ctx context.Context) (string, error) {
	status, err := c.Status(ctx)
	if err != nil {
		return "", err
	}
	if status.Account == nil {
		return "", nil
	}
	return strings.TrimSpace(status.Account.Ref()), nil
}

// Status is the public account state returned by /api/ilink/status.
type Status struct {
	SelectionRevision string        `json:"selectionRevision"`
	Implementation    string        `json:"implementation"`
	Account           *AccountView  `json:"account"`
	Accounts          []AccountView `json:"accounts"`
	Warnings          []string      `json:"warnings"`
	Version           string        `json:"-"`
	Protocol          int           `json:"-"`
}

// KeepAliveResult is the public result of account keepalive.
type KeepAliveResult struct {
	Account  *AccountView  `json:"account"`
	Accounts []AccountView `json:"accounts"`
	All      bool          `json:"all"`
}

// Health is the sidecar build identity.
type Health struct {
	Version string `json:"version"`
	Build   string `json:"build"`
	PID     int    `json:"pid"`
	Exe     string `json:"exe"`
}

// LoginQR is the response of /api/ilink/login/qr.
type LoginQR struct {
	SessionID   string `json:"sessionId"`
	QRContent   string `json:"qrContent"`
	QRImage     string `json:"qrImage"`
	ExpiresIn   int    `json:"expiresIn"`
	Product     string `json:"product"`
	ChannelName string `json:"channelName"`
}

// LoginCheck is the response of /api/ilink/login/check.
type LoginCheck struct {
	Status   string `json:"status"`
	NickName string `json:"nickName"`
	Avatar   string `json:"avatar"`
	OpenID   string `json:"openid"`
	Message  string `json:"message"`
}

// DownloadOptions maps to /api/ilink/download.
type DownloadOptions struct {
	AppID       string `json:"appid,omitempty"`
	Username    string `json:"username,omitempty"`
	Out         string `json:"out"`
	VersionType int    `json:"versionType,omitempty"`
	Version     string `json:"version,omitempty"`
	AllPackages bool   `json:"allPackages,omitempty"`
	Concurrency int    `json:"concurrency,omitempty"`
	Unpack      bool   `json:"unpack,omitempty"`
	Beautify    bool   `json:"beautify,omitempty"`
}

// DownloadResult is the subset of /api/ilink/download's data we expose.
type DownloadResult struct {
	AppID       string `json:"appid"`
	Username    string `json:"username"`
	OutDir      string `json:"outDir"`
	UnpackedDir string `json:"unpackedDir"`
	Packages    []struct {
		Module string `json:"module"`
		Type   int    `json:"type"`
		Size   int64  `json:"size"`
		Path   string `json:"path"`
		Error  string `json:"error"`
	} `json:"packages"`
}

// Progress is a structured progress snapshot parsed from sidecar events.
type Progress struct {
	Done    int    `json:"done"`
	Total   int    `json:"total"`
	Module  string `json:"module"`
	Message string `json:"message"`
	Stage   string `json:"stage"` // download | reconstruct | done | other
}

// New constructs a client; it never starts a process until Ensure is called.
func New(o Options) *Client {
	if strings.TrimSpace(o.BaseURL) == "" {
		o.BaseURL = defaultBase
	}
	o.BaseURL = strings.TrimRight(o.BaseURL, "/")
	c := &Client{opts: o, http: &http.Client{
		Timeout: 15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}
	if o.ExePath == "" {
		c.opts.ExePath, c.searched = resolveExe(o.ManagedDir, o.Workspace)
	}
	return c
}

func isExistingFile(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

func newestVersionExe(versionsDir string) string {
	entries, err := os.ReadDir(versionsDir)
	if err != nil {
		return ""
	}
	type cand struct {
		path string
		mod  time.Time
	}
	var found []cand
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		for _, name := range []string{"wxapkg-dump", "wx-dump"} {
			path := filepath.Join(versionsDir, entry.Name(), name)
			if st, err := os.Stat(path); err == nil && !st.IsDir() {
				found = append(found, cand{path, st.ModTime()})
			}
		}
	}
	if len(found) == 0 {
		return ""
	}
	sort.SliceStable(found, func(i, j int) bool { return found[i].mod.After(found[j].mod) })
	return found[0].path
}

// resolveExe locates a Linux sidecar binary. Order: env override, versioned
// managed directory, executable/working/data directories, then PATH.
func resolveExe(extraDataDirs ...string) (string, []string) {
	var searched []string
	for _, env := range []string{"WXAPKG_DUMP_EXE", "WMPF_WX_DUMP"} {
		if v := strings.TrimSpace(os.Getenv(env)); v != "" {
			if isExistingFile(v) {
				return v, nil
			}
			searched = append(searched, v)
		}
	}
	var candidates []string
	var dataDirs []string
	for _, dir := range extraDataDirs {
		if dir != "" {
			dataDirs = append(dataDirs, dir)
		}
	}
	if profile := strings.TrimSpace(os.Getenv("WMPF_PROFILE")); profile != "" {
		candidates = append(candidates, filepath.Join(profile, "bin", "wxapkg-dump"), filepath.Join(profile, "bin", "wx-dump"))
		dataDirs = append(dataDirs, profile)
	}
	if self, err := os.Executable(); err == nil {
		dir := filepath.Dir(self)
		for _, name := range []string{"wxapkg-dump", "wx-dump"} {
			candidates = append(candidates,
				filepath.Join(dir, name),
				filepath.Join(dir, "bin", name),
				filepath.Join(dir, "data", "bin", name),
			)
		}
		dataDirs = append(dataDirs, filepath.Join(dir, "data"))
	}
	if wd, err := os.Getwd(); err == nil {
		for _, name := range []string{"wxapkg-dump", "wx-dump"} {
			candidates = append(candidates, filepath.Join(wd, name), filepath.Join(wd, "bin", name))
		}
		dataDirs = append(dataDirs, filepath.Join(wd, "data"))
	}
	for _, dataDir := range dataDirs {
		versionsDir := filepath.Join(dataDir, "bin", "versions")
		if found := newestVersionExe(versionsDir); found != "" {
			return found, nil
		}
		searched = append(searched, filepath.Join(versionsDir, "*", "wxapkg-dump"))
	}
	for _, candidate := range candidates {
		if isExistingFile(candidate) {
			return candidate, nil
		}
		searched = append(searched, candidate)
	}
	for _, name := range []string{"wxapkg-dump", "wx-dump"} {
		if path, err := exec.LookPath(name); err == nil {
			return path, nil
		}
		searched = append(searched, "PATH:"+name)
	}
	return "wxapkg-dump", searched
}

// ResolveExe returns the configured binary path for diagnostics.
func (c *Client) ResolveExe() string { return c.opts.ExePath }

// CanStart reports whether Ensure could launch the configured sidecar binary.
func (c *Client) CanStart() bool {
	return c.opts.AutoStart && isExistingFile(c.opts.ExePath)
}

// BaseURL returns the configured HTTP base URL.
func (c *Client) BaseURL() string { return c.opts.BaseURL }

// Workspace returns the configured sidecar workspace.
func (c *Client) Workspace() string { return c.opts.Workspace }

func (c *Client) logf(format string, args ...any) {
	if c.opts.Logf != nil {
		c.opts.Logf(format, args...)
	}
}

func (c *Client) baseHost() string {
	u := strings.TrimPrefix(c.opts.BaseURL, "http://")
	if i := strings.IndexAny(u, "/:"); i > 0 {
		return u[:i]
	}
	return u
}

func (c *Client) port() int {
	u := strings.TrimPrefix(c.opts.BaseURL, "http://")
	if i := strings.LastIndex(u, ":"); i > 0 {
		n, _ := strconv.Atoi(strings.TrimPrefix(u[i+1:], "/"))
		return n
	}
	return 80
}

// Reachable reports whether the HTTP API answers with a sidecar envelope.
func (c *Client) Reachable(ctx context.Context) bool {
	return c.probeHealthy(ctx, healthPath) || c.probeHealthy(ctx, statusPath)
}

func (c *Client) probeHealthy(ctx context.Context, path string) bool {
	probeCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, c.opts.BaseURL+path, nil)
	if err != nil {
		return false
	}
	if c.opts.AdminKey != "" {
		req.Header.Set("x-admin-key", c.opts.AdminKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil {
		return false
	}
	var env Envelope
	return json.Unmarshal(body, &env) == nil && env.OK
}

// Ensure starts the configured sidecar when it is not already reachable.
func (c *Client) Ensure(ctx context.Context) error {
	if c.Reachable(ctx) {
		if _, err := c.Status(ctx); err != nil {
			return fmt.Errorf("端口 %s 已被不兼容服务占用：%w", net.JoinHostPort(c.baseHost(), strconv.Itoa(c.port())), err)
		}
		if supported, err := c.contractCompatible(ctx); err != nil {
			return fmt.Errorf("无法确认 wxapkg-dump 版本（账号保活探测失败）：%w", err)
		} else if supported {
			return nil
		}
		if !c.opts.AutoStart {
			return c.incompatibleSidecarError()
		}
		if err := c.replaceIncompatibleSidecar(ctx); err != nil {
			return err
		}
	}
	if !c.opts.AutoStart {
		return errors.New("wxapkg-dump server 未运行")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.Reachable(ctx) {
		if supported, err := c.contractCompatible(ctx); err == nil && supported {
			return nil
		}
	}
	if !isExistingFile(c.opts.ExePath) {
		if resolved, searched := resolveExe(inferDataDir(c.opts.ManagedDir), c.opts.Workspace); resolved != c.opts.ExePath {
			c.opts.ExePath, c.searched = resolved, searched
		}
	}
	if !isExistingFile(c.opts.ExePath) {
		hint := "请确认程序目录下存在 wxapkg-dump/wx-dump，或设置 WXAPKG_DUMP_EXE"
		if len(c.searched) > 0 {
			hint += "；已查找：" + strings.Join(c.searched, "、")
		}
		return fmt.Errorf("未找到 sidecar：%s", hint)
	}
	return c.startLocked(ctx)
}

func inferDataDir(managedDir string) string {
	cleaned := filepath.Clean(strings.TrimSpace(managedDir))
	if cleaned == "" || cleaned == "." {
		return ""
	}
	if strings.EqualFold(filepath.Base(cleaned), "bin") {
		return filepath.Dir(cleaned)
	}
	return cleaned
}

func (c *Client) contractCompatible(ctx context.Context) (bool, error) {
	caps, err := c.Capabilities(ctx)
	if err != nil {
		return false, fmt.Errorf("无法读取 wx-dump 能力声明：%w", err)
	}
	if caps.APIVersion != "v1" || caps.AccountOwner != "wx-dump" {
		return false, fmt.Errorf("wx-dump API 不兼容：apiVersion=%q accountOwner=%q", caps.APIVersion, caps.AccountOwner)
	}
	if !caps.Capabilities.Accounts || !caps.Capabilities.Login || !caps.Capabilities.LoginCallback || !caps.Capabilities.Keepalive || !caps.Capabilities.AccountHealth || !caps.Capabilities.Export || !caps.Capabilities.Events {
		return false, errors.New("wx-dump 缺少账号生命周期能力")
	}
	return true, nil
}
func (c *Client) startLocked(ctx context.Context) error {
	args := []string{"serve", "--bind", net.JoinHostPort(c.baseHost(), strconv.Itoa(c.port()))}
	if c.opts.Workspace != "" {
		args = append(args, "--workspace", c.opts.Workspace)
	}
	cmd := exec.Command(c.opts.ExePath, args...)
	env := os.Environ()
	if c.opts.RemoteHome != "" {
		env = withEnv(env, "WXAPKG_REMOTE_HOME", c.opts.RemoteHome)
	}
	cmd.Env = env
	setProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	c.cmd = cmd
	go func(started *exec.Cmd) {
		_ = started.Wait()
		c.mu.Lock()
		if c.cmd == started {
			c.cmd = nil
		}
		c.mu.Unlock()
	}(cmd)
	c.logf("wxapkg-dump sidecar 已启动：%s", c.opts.BaseURL)
	waitCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if c.Reachable(waitCtx) {
			return nil
		}
		select {
		case <-ticker.C:
		case <-waitCtx.Done():
			_ = cmd.Process.Kill()
			c.mu.Lock()
			if c.cmd == cmd {
				c.cmd = nil
			}
			c.mu.Unlock()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return errors.New("wxapkg-dump server 启动超时")
		}
	}
}

func withEnv(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, item := range env {
		if !strings.HasPrefix(item, prefix) {
			out = append(out, item)
		}
	}
	return append(out, prefix+value)
}

// Stop terminates only a sidecar started by this client.
func (c *Client) Stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cmd != nil && c.cmd.Process != nil {
		stopStartedProcess(c.cmd)
		c.cmd = nil
		c.logf("wxapkg-dump sidecar 已停止")
	}
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	return c.doTimeout(ctx, method, path, in, out, 0)
}

func (c *Client) doTimeout(ctx context.Context, method, path string, in, out any, timeout time.Duration) error {
	var rdr io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.opts.BaseURL+path, rdr)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.opts.AdminKey != "" {
		req.Header.Set("x-admin-key", c.opts.AdminKey)
	}
	cli := c.http
	if timeout > 0 {
		clone := *c.http
		clone.Timeout = timeout
		cli = &clone
	}
	resp, err := cli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	var env Envelope
	if err := json.Unmarshal(body, &env); err != nil {
		head := body
		if len(head) > 200 {
			head = head[:200]
		}
		return fmt.Errorf("wxapkg-dump 响应无效 (HTTP %d): %s", resp.StatusCode, string(head))
	}
	if !env.OK {
		if env.Error != nil {
			return fmt.Errorf("%s: %s", env.Error.Code, env.Error.Message)
		}
		return fmt.Errorf("wxapkg-dump 返回失败 (HTTP %d)", resp.StatusCode)
	}
	if out != nil && len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, out); err != nil {
			return err
		}
	}
	if status, ok := out.(*Status); ok {
		status.Version = env.Version
		status.Protocol = env.Protocol
	}
	return nil
}

// Status returns the sidecar's public account state.
func (c *Client) Status(ctx context.Context) (Status, error) {
	var s Status
	err := c.do(ctx, http.MethodGet, statusPath, nil, &s)
	return s, err
}

// Health reads the sidecar's self-description.
func (c *Client) Health(ctx context.Context) (Health, error) {
	var h Health
	err := c.do(ctx, http.MethodGet, healthPath, nil, &h)
	return h, err
}

// KeepAlive renews the current account session in the sidecar.
func (c *Client) KeepAlive(ctx context.Context) (KeepAliveResult, error) {
	var out KeepAliveResult
	err := c.doTimeout(ctx, http.MethodPost, keepAlivePath, map[string]any{}, &out, 90*time.Second)
	return out, err
}

// LoginQR creates a QR login session on one channel. An empty product means
// the sidecar default (App Store); pcmgr passes {"product":"pcmgr"}.
func (c *Client) LoginQR(ctx context.Context, product string) (LoginQR, error) {
	body := map[string]any{}
	if name := strings.TrimSpace(product); name != "" {
		body["product"] = name
	}
	var q LoginQR
	err := c.doTimeout(ctx, http.MethodPost, loginQRPath, body, &q, 60*time.Second)
	return q, err
}

// Channels lists login channels supported by the sidecar.
func (c *Client) Channels(ctx context.Context) ([]ChannelOption, error) {
	var out struct {
		Channels []ChannelOption `json:"channels"`
	}
	if err := c.do(ctx, http.MethodGet, channelsPath, nil, &out); err != nil {
		return nil, err
	}
	return out.Channels, nil
}

// CheckQR polls one QR login session (server-side long poll).
func (c *Client) CheckQR(ctx context.Context, sessionID string) (LoginCheck, error) {
	var s LoginCheck
	err := c.doTimeout(ctx, http.MethodPost, loginCheck, map[string]any{"sessionId": sessionID}, &s, 60*time.Second)
	return s, err
}

// Accounts lists every remembered account.
func (c *Client) Accounts(ctx context.Context) ([]AccountView, error) {
	var out struct {
		Accounts []AccountView `json:"accounts"`
	}
	if err := c.do(ctx, http.MethodGet, accountsPath, nil, &out); err != nil {
		return nil, err
	}
	return out.Accounts, nil
}

// SelectAccount makes a remembered account current.
func (c *Client) SelectAccount(ctx context.Context, ref string) error {
	ref = strings.TrimSpace(ref)
	return c.do(ctx, http.MethodPost, selectPath, map[string]any{"identity": ref, "openid": ref}, nil)
}

// DeleteAccount removes one remembered account.
func (c *Client) DeleteAccount(ctx context.Context, ref string) error {
	return c.do(ctx, http.MethodDelete, "/api/ilink/account/"+url.PathEscape(strings.TrimSpace(ref)), nil, nil)
}

// Download exports packages from the remote service (blocking; 10 minute cap).
func (c *Client) Download(ctx context.Context, o DownloadOptions) (DownloadResult, error) {
	var d DownloadResult
	if o.AppID == "" && o.Username == "" {
		return d, errors.New("appid 或 username 必填")
	}
	if o.Out == "" {
		return d, errors.New("导出目录不能为空")
	}
	if o.Concurrency < 1 || o.Concurrency > 10 {
		o.Concurrency = 3
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	err := c.doTimeout(ctx, http.MethodPost, downloadPath, o, &d, 10*time.Minute)
	return d, err
}

// SubscribeEvents reads /api/events SSE progress until ctx is cancelled.
func (c *Client) SubscribeEvents(ctx context.Context, onEvent func(Progress)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.opts.BaseURL+eventsPath, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	if c.opts.AdminKey != "" {
		req.Header.Set("x-admin-key", c.opts.AdminKey)
	}
	cli := &http.Client{}
	resp, err := cli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("events 端点 HTTP %d", resp.StatusCode)
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 16<<10), 1<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		var ev struct {
			Level   string `json:"level"`
			Message string `json:"message"`
		}
		if json.Unmarshal([]byte(payload), &ev) != nil {
			continue
		}
		p := parseProgress(ev.Message)
		p.Message = ev.Message
		onEvent(p)
	}
	return scanner.Err()
}

func parseProgress(msg string) Progress {
	p := Progress{Stage: "other"}
	if m := reDownload.FindStringSubmatch(msg); m != nil {
		p.Stage = "download"
		p.Done, _ = strconv.Atoi(m[1])
		p.Total, _ = strconv.Atoi(m[2])
		p.Module = m[3]
	} else if m := reReconstruct.FindStringSubmatch(msg); m != nil {
		p.Stage = "reconstruct"
		p.Done, _ = strconv.Atoi(m[1])
		p.Total, _ = strconv.Atoi(m[2])
		p.Module = m[3]
	} else if m := reDownloaded.FindStringSubmatch(msg); m != nil {
		p.Stage = "done"
		p.Done, _ = strconv.Atoi(m[1])
		p.Total, _ = strconv.Atoi(m[2])
	} else if m := reUnpackFiles.FindStringSubmatch(msg); m != nil {
		p.Stage = "reconstruct"
		p.Done, _ = strconv.Atoi(m[1])
		p.Total = p.Done
	}
	return p
}
