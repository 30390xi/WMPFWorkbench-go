// Package login presents the public wx-dump account API to the workbench.
package login

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"wmpf-lab/session/dumpclient"
	"wmpf-lab/session/toolkit"
)

// Deps holds the service client and UI-only polling options. Missing service
// configuration never selects an alternate login implementation.
type Deps struct {
	Dump         *dumpclient.Client
	AccountStore string
	PollInterval time.Duration
}

const DefaultTimeout = 5 * time.Minute

// States of login_status.
const (
	StatusNone    = "none"    // no saved account
	StatusValid   = "valid"   // saved and not expired
	StatusExpired = "expired" // saved, token lifetime over
	StatusRevoked = "revoked" // the vendor no longer honors the saved login
)

// States of the login tool.
const (
	LoginStarting  = "starting"
	LoginPending   = "pending"
	LoginScanned   = "scanned"
	LoginSaved     = "saved"
	LoginCancelled = "cancelled"
	LoginExpired   = "expired"
	LoginFailed    = "failed"

	defaultTimeoutS = 300
	maxTimeoutS     = 3600
	flowRetention   = 10 * time.Minute
)

const statusDescription = "检查当前账号的本地登录状态和到期时间。需要登录时调用 login 获取二维码，由用户在微信中扫码确认。"

const loginDescription = `发起或查询微信扫码登录，并管理本机已保存的账号（无需终端，账号只保存在本机）。
action=start：新建一次登录，立即返回 login_id 和二维码 qr_image（JPEG data URI），把它展示给用户用微信扫；状态依次为 pending → scanned → saved（含 identity），或 expired / cancelled / failed。
action=status：带 login_id 查询进度，pending/scanned 时再次返回 qr_image。
action=cancel：终止该次登录。
action=channels：列出支持的登录渠道（仅保留电脑管家）。
action=accounts：列出本机已保存账号和当前账号。
action=keepalive：检查并刷新当前账号会话。
action=select：切换当前账号，传 account（账号标识）。
action=delete：删除本机保存的账号，传 account（账号标识）。
省略 action 时带 login_id 查询，否则新建。扫描和确认需要用户的手机，工具无法代扫。`

const statusSchema = `{"properties":{},"title":"参数","type":"object"}`

const loginSchema = `{"type":"object","title":"参数","properties":{` +
	`"action":{"type":"string","default":"","enum":["start","status","cancel","channels","accounts","keepalive","select","delete"],"title":"动作","description":"留空：带 login_id 查询，否则新建登录"},` +
	`"login_id":{"type":"string","default":"","title":"登录 ID","description":"action=start 返回的 ID"},` +
	`"channel":{"type":"string","default":"pcmgr","enum":["pcmgr"],"title":"登录渠道","description":"pcmgr（电脑管家）"},` +
	`"account":{"type":"string","default":"","title":"账号","description":"action=select/delete 时的账号标识（id/identity/openid）"},` +
	`"timeout_seconds":{"type":"integer","default":300,"title":"超时","description":"本次登录等待扫描与确认的秒数（默认 300，最长 3600）"}}}`

// Register adds login_status and login to add.
func Register(add toolkit.Adder, deps Deps) {
	m := newManager(deps)
	add.Add(toolkit.Tool{Name: "login_status", Description: statusDescription, Schema: statusSchema, Call: m.status})
	add.Add(toolkit.Tool{Name: "login", Description: loginDescription, Schema: loginSchema, Call: m.login})
}

// Tools returns login_status and login without an Adder.
func Tools(deps Deps) []toolkit.Tool {
	var tools []toolkit.Tool
	Register(toolkit.Func(func(tool toolkit.Tool) { tools = append(tools, tool) }), deps)
	return tools
}

func (m *manager) status(ctx context.Context, _ json.RawMessage) (any, error) {
	return m.sidecarStatus(ctx)
}

// flow is one QR login the login tool started.
type flow struct {
	id        string
	done      chan struct{}
	cancel    context.CancelFunc
	expiresAt time.Time

	mu      sync.Mutex
	state   string
	qrImage string
	detail  map[string]any
}

func (f *flow) view() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]any{"ok": true, "login_id": f.id, "state": f.state, "expires_at": f.expiresAt.UTC().Format(time.RFC3339)}
	for key, value := range f.detail {
		out[key] = value
	}
	switch f.state {
	case LoginStarting, LoginPending, LoginScanned:
		out["qr_image"] = f.qrImage
	}
	out["hint"] = map[string]string{
		LoginStarting:  "the QR code is being requested; call again with action=status",
		LoginPending:   "show qr_image to the user, who scans it with WeChat and confirms the authorization; then call again with action=status",
		LoginScanned:   "scanned; the user confirms on the phone, call again with action=status",
		LoginSaved:     "wx-dump confirmed the selected account",
		LoginExpired:   "the QR code is no longer valid; call again with action=start",
		LoginCancelled: "cancelled; call again with action=start for a new QR code",
		LoginFailed:    "call again with action=start for a new QR code",
	}[f.state]
	return out
}

func (f *flow) set(state string, detail map[string]any) {
	f.mu.Lock()
	f.state = state
	if detail != nil {
		f.detail = detail
	}
	f.mu.Unlock()
}

type manager struct {
	deps Deps

	mu           sync.Mutex
	flows        map[string]*flow
	events       *AccountEventHub
	lastRevision int64
}

func newManager(deps Deps) *manager {
	return &manager{deps: deps, flows: map[string]*flow{}, events: NewAccountEventHub()}
}

func (m *manager) login(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		Action         string `json:"action"`
		LoginID        string `json:"login_id"`
		Channel        string `json:"channel"`
		Account        string `json:"account"`
		TimeoutSeconds int    `json:"timeout_seconds"`
	}
	if len(strings.TrimSpace(string(args))) > 0 {
		if err := json.Unmarshal(args, &a); err != nil {
			return nil, fmt.Errorf("arguments: %w", err)
		}
	}
	if a.Action == "" {
		if a.LoginID != "" {
			a.Action = "status"
		} else {
			a.Action = "start"
		}
	}
	return m.loginSidecar(ctx, a.Action, a.LoginID, a.Channel, a.Account, a.TimeoutSeconds)
}

func (m *manager) get(id string) *flow {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sweepLocked(time.Now())
	return m.flows[id]
}

// sweepLocked forgets finished flows a while after their time was up.
func (m *manager) sweepLocked(now time.Time) {
	for id, f := range m.flows {
		select {
		case <-f.done:
			if now.Sub(f.expiresAt) > flowRetention {
				delete(m.flows, id)
			}
		default:
		}
	}
}

func newLoginID() (string, error) {
	var key [8]byte
	if _, err := rand.Read(key[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(key[:]), nil
}
