package login

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"wmpf-lab/session/account"
	"wmpf-lab/session/dumpclient"
)

func sidecarStore(deps Deps) string {
	if strings.TrimSpace(deps.AccountStore) != "" {
		return deps.AccountStore
	}
	return account.DefaultStoreDir()
}

func (m *manager) sidecarStatus(ctx context.Context) (any, error) {
	store := sidecarStore(m.deps)
	out := map[string]any{"ok": true, "accounts": []any{}, "checked_online": false}
	loginService := map[string]any{"url": "", "running": false, "healthy": false}
	queryFailed := false
	if m.deps.Dump != nil {
		loginService["url"] = m.deps.Dump.BaseURL()
		reachable := m.dumpReachable(ctx)
		if !reachable && m.deps.Dump.CanStart() {
			ensureCtx, cancelEnsure := context.WithTimeout(ctx, 10*time.Second)
			if err := m.deps.Dump.Ensure(ensureCtx); err == nil {
				reachable = true
			} else {
				loginService["error"] = "授权服务不可用"
			}
			cancelEnsure()
		}
		loginService["running"], loginService["healthy"] = reachable, reachable
		if reachable {
			st, err := m.deps.Dump.Status(ctx)
			if err == nil {
				loginService["version"], loginService["protocol"] = st.Version, st.Protocol
				out = m.accountSnapshot(st)
			} else {
				queryFailed = true
				loginService["healthy"] = false
				loginService["error"] = "授权服务状态读取失败"
			}
		} else {
			queryFailed = true
			if _, ok := loginService["error"]; !ok {
				loginService["error"] = "授权服务不可用"
			}
		}
	} else {
		queryFailed = true
		loginService["error"] = "授权服务未配置"
	}
	out["login_service"] = loginService
	if queryFailed {
		out["ok"] = false
		out["error"] = "账号状态不可用"
		out["diagnostic"] = map[string]any{"code": "unavailable", "message": "账号查询服务不可用"}
	}
	out["workspace_id"] = PublicWorkspaceID(store)
	projectPublicAccounts(out)
	m.observeAccountStatus(out, "refresh")
	return out, nil
}

func (m *manager) dumpReachable(ctx context.Context) bool {
	probeCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	return m.deps.Dump.Reachable(probeCtx)
}

// accountSnapshot is built from exactly one response. The caller must never
// combine identities, dates or flags with a stale local mirror.
func (m *manager) accountSnapshot(st dumpclient.Status) map[string]any {
	out := map[string]any{
		"ok": true, "checked_online": true,
		"workspace_id": PublicWorkspaceID(sidecarStore(m.deps)),
	}
	setSidecarRows(out, st, visibleAccountRows(st))
	return out
}

func setSidecarRows(out map[string]any, st dumpclient.Status, rows []any) {
	out["accounts"] = rows
	for _, item := range rows {
		row := item.(map[string]any)
		if row["current"] == true {
			out["identity"], out["online"] = publicString(row, "id"), row["online"] == true
			return
		}
	}
	if st.Account != nil {
		out["identity"], out["online"] = st.Account.Ref(), st.Account.Online
	}
}

// visibleAccountRows removes duplicate rows. Channel visibility itself is
// enforced by the shared public projection so there is only one rule.
func visibleAccountRows(st dumpclient.Status) []any {
	rows := make([]any, 0, len(st.Accounts)+1)
	// The singular account and the corresponding list item describe the
	// same selection. Conflicting marks on other rows go to the projection.
	if st.Account != nil {
		current := *st.Account
		current.Current = true
		rows = append(rows, accountViewRow(current))
	}
	for _, a := range st.Accounts {
		if st.Account != nil && a.Ref() != "" && a.Ref() == st.Account.Ref() && a.Provider == st.Account.Provider {
			continue
		}
		rows = append(rows, accountViewRow(a))
	}
	return rows
}

func accountViewRow(a dumpclient.AccountView) map[string]any {
	id := a.Ref()
	row := map[string]any{
		"id": id, "openid": a.OpenID, "nickname": a.NickName, "avatar": a.Avatar,
		"provider": a.Provider, "provider_name": a.ProviderName, "identity": a.Ref(),
		"status": a.Status, "online": a.Online, "current": a.Current,
		"statusEn": a.StatusEn,
	}
	if a.LastRefresh > 0 {
		row["last_checked_at"] = a.LastRefresh
	}
	return row
}

func (m *manager) loginSidecar(ctx context.Context, action, loginID, channel, accountRef string, timeoutSeconds int) (any, error) {
	switch action {
	case "start":
		return m.startSidecar(ctx, channel, timeoutSeconds)
	case "status":
		f := m.get(loginID)
		if f == nil {
			return nil, fmt.Errorf("unknown login_id %q", loginID)
		}
		return f.view(), nil
	case "cancel":
		f := m.get(loginID)
		if f == nil {
			return nil, fmt.Errorf("unknown login_id %q", loginID)
		}
		f.cancel()
		select {
		case <-f.done:
		case <-time.After(15 * time.Second):
			return nil, errors.New("the login did not stop within 15s")
		}
		return f.view(), nil
	case "channels":
		return m.sidecarChannels(ctx)
	case "accounts", "list":
		return m.sidecarAccounts(ctx)
	case "keepalive", "refresh":
		return m.sidecarKeepAlive(ctx)
	case "select":
		return m.sidecarSelect(ctx, accountRef)
	case "delete":
		return m.sidecarDelete(ctx, accountRef)
	default:
		return nil, fmt.Errorf("unknown action %q (start, status, cancel, channels, accounts, keepalive, select or delete)", action)
	}
}

func (m *manager) ensureSidecar(ctx context.Context) error {
	if m.deps.Dump == nil {
		return errors.New("wxapkg-dump client is not configured")
	}
	if m.dumpReachable(ctx) {
		return nil
	}
	return m.deps.Dump.Ensure(ctx)
}

func (m *manager) sidecarChannels(ctx context.Context) (any, error) {
	if err := m.ensureSidecar(ctx); err != nil {
		return nil, err
	}
	channels, err := m.deps.Dump.Channels(ctx)
	if err != nil {
		return nil, err
	}
	rows := make([]map[string]any, 0, len(channels))
	for _, ch := range channels {
		if !PublicChannel(ch.ID, ch.Name) {
			continue
		}
		rows = append(rows, map[string]any{
			"id": ch.ID, "name": ch.Name, "available": ch.Available, "default": ch.Default,
		})
	}
	return map[string]any{"ok": true, "channels": rows}, nil
}

func (m *manager) sidecarAccounts(ctx context.Context) (any, error) {
	return m.sidecarAccountsReason(ctx, "refresh")
}

func (m *manager) sidecarAccountsReason(ctx context.Context, reason string) (any, error) {
	if err := m.ensureSidecar(ctx); err != nil {
		return publicUnavailable("账号查询服务不可用", "unavailable"), nil
	}
	st, err := m.deps.Dump.Status(ctx)
	if err != nil {
		return publicUnavailable("账号查询服务不可用", "unavailable"), nil
	}
	out := m.accountSnapshot(st)
	projectPublicAccounts(out)
	m.observeAccountStatus(out, reason)
	return out, nil
}

func (m *manager) sidecarKeepAlive(ctx context.Context) (any, error) {
	if err := m.ensureSidecar(ctx); err != nil {
		return nil, err
	}
	if _, err := m.deps.Dump.KeepAlive(ctx); err != nil {
		return nil, err
	}
	st, err := m.deps.Dump.Status(ctx)
	if err != nil {
		return nil, err
	}
	out := m.accountSnapshot(st)
	projectPublicAccounts(out)
	if check, ok := CurrentAccountCheck(out, time.Now().Unix(), ""); ok {
		ApplyAccountCheck(out, check)
	}
	m.observeAccountStatus(out, "keepalive")
	return out, nil
}

func (m *manager) sidecarSelect(ctx context.Context, ref string) (any, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, errors.New("account is required for action=select")
	}
	if err := m.ensureSidecar(ctx); err != nil {
		return nil, err
	}
	beforeAny, _ := m.sidecarAccounts(ctx)
	before, _ := beforeAny.(map[string]any)
	if err := m.deps.Dump.SelectAccount(ctx, ref); err != nil {
		return nil, err
	}
	out, err := m.sidecarAccountsReason(ctx, "select")
	if err != nil {
		return nil, err
	}
	if view, ok := out.(map[string]any); ok {
		view["change"] = AccountSelectChangeResult(before, view, ref)
	}
	return out, nil
}

func (m *manager) sidecarDelete(ctx context.Context, ref string) (any, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, errors.New("account is required for action=delete")
	}
	if err := m.ensureSidecar(ctx); err != nil {
		return nil, err
	}
	beforeAny, _ := m.sidecarAccounts(ctx)
	before, _ := beforeAny.(map[string]any)
	if err := m.deps.Dump.DeleteAccount(ctx, ref); err != nil {
		return nil, err
	}
	out, err := m.sidecarAccountsReason(ctx, "delete")
	if err != nil {
		return nil, err
	}
	if view, ok := out.(map[string]any); ok {
		view["deleted"] = ref
		view["change"] = AccountDeleteChangeResult(before, view, ref)
	}
	return out, nil
}

func normalizeChannel(channel string) (string, string, error) {
	switch strings.ToLower(strings.TrimSpace(channel)) {
	case "", "pcmgr":
		// Only PC Manager stays enabled in the workbench.
		return "pcmgr", "pcmgr", nil
	case "appstore", "yyb", "应用宝":
		return "", "", fmt.Errorf("应用宝渠道已隐藏，请使用电脑管家渠道登录")
	default:
		return "", "", fmt.Errorf("unsupported login channel %q (expected pcmgr)", channel)
	}
}

func normalizeQRImageData(raw string) (string, []byte) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	lower := strings.ToLower(raw)
	if strings.HasPrefix(lower, "data:image/") {
		if idx := strings.Index(raw, "base64,"); idx >= 0 {
			if data, err := base64.StdEncoding.DecodeString(raw[idx+7:]); err == nil {
				return raw, data
			}
		}
		return raw, nil
	}
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return raw, nil
	}
	data, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return raw, nil
	}
	mime := http.DetectContentType(data)
	if mime != "image/jpeg" && mime != "image/png" {
		mime = "image/png"
	}
	return "data:" + mime + ";base64," + raw, data
}

func (m *manager) startSidecar(ctx context.Context, channel string, timeoutSeconds int) (any, error) {
	timeout := time.Duration(defaultTimeoutS) * time.Second
	if timeoutSeconds != 0 {
		if timeoutSeconds < 10 || timeoutSeconds > maxTimeoutS {
			return nil, fmt.Errorf("timeout_seconds must be between 10 and %d", maxTimeoutS)
		}
		timeout = time.Duration(timeoutSeconds) * time.Second
	}
	canonical, product, err := normalizeChannel(channel)
	if err != nil {
		return nil, err
	}
	if m.deps.Dump == nil {
		return nil, errors.New("wxapkg-dump client is not configured")
	}
	id, err := newLoginID()
	if err != nil {
		return nil, err
	}
	flowCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	f := &flow{id: id, done: make(chan struct{}), cancel: cancel, expiresAt: time.Now().Add(timeout), state: LoginStarting}
	f.detail = map[string]any{"channel": canonical}
	m.mu.Lock()
	m.sweepLocked(time.Now())
	m.flows[id] = f
	m.mu.Unlock()
	qrReady := make(chan struct{})
	var readyOnce sync.Once
	signalReady := func() { readyOnce.Do(func() { close(qrReady) }) }
	go func() {
		defer close(f.done)
		defer cancel()
		runCtx, cancelRun := context.WithTimeout(flowCtx, timeout)
		defer cancelRun()
		if !m.deps.Dump.Reachable(runCtx) {
			if err := m.deps.Dump.Ensure(runCtx); err != nil {
				f.set(LoginFailed, map[string]any{"ok": false, "error": err.Error()})
				signalReady()
				return
			}
		}
		if channels, err := m.deps.Dump.Channels(runCtx); err == nil && len(channels) > 0 {
			available := false
			for _, ch := range channels {
				id := strings.ToLower(strings.TrimSpace(ch.ID))
				if id == canonical && ch.Available {
					available = true
					break
				}
			}
			if !available {
				f.set(LoginFailed, map[string]any{"ok": false, "error": fmt.Sprintf("wxapkg-dump 不支持登录渠道 %s", canonical)})
				signalReady()
				return
			}
		}
		q, err := m.deps.Dump.LoginQR(runCtx, product)
		if err != nil {
			f.set(LoginFailed, map[string]any{"ok": false, "error": err.Error()})
			signalReady()
			return
		}
		qrImage, _ := normalizeQRImageData(q.QRImage)
		productName := strings.ToLower(strings.TrimSpace(q.Product))
		if productName == "" {
			productName = canonical
		}
		expires := q.ExpiresIn
		if expires <= 0 {
			expires = int(timeout.Seconds())
		}
		f.mu.Lock()
		f.qrImage = qrImage
		if expires > 0 {
			f.expiresAt = time.Now().Add(time.Duration(expires) * time.Second)
		}
		f.detail = map[string]any{"channel": productName, "expires_in": expires, "qr_content": q.QRContent}
		f.state = LoginPending
		f.mu.Unlock()
		signalReady()
		for {
			if runCtx.Err() != nil {
				if flowCtx.Err() != nil {
					f.set(LoginCancelled, nil)
				} else {
					f.set(LoginExpired, nil)
				}
				return
			}
			check, err := m.deps.Dump.CheckQR(runCtx, q.SessionID)
			if err != nil {
				if flowCtx.Err() != nil {
					f.set(LoginCancelled, nil)
					return
				}
				if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
					f.set(LoginExpired, nil)
					return
				}
				f.set(LoginFailed, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			switch strings.ToLower(strings.TrimSpace(check.Status)) {
			case "waiting", "pending":
				f.set(LoginPending, nil)
			case "scanned", "authorized":
				// Reference reports scanned/authorized as authorized; keep the
				// tool's existing "scanned" state so the UI keeps polling.
				f.set(LoginScanned, nil)
			case "confirmed":
				detail := map[string]any{
					"ok":      true,
					"channel": productName, "provider": canonical, "nickname": check.NickName,
					"openid": check.OpenID, "identity": "",
				}
				// A callback is not proof of a committed account. Only the
				// service's public readback can confirm which account won.
				afterAny, readErr := m.sidecarAccountsReason(runCtx, "login")
				after, ok := afterAny.(map[string]any)
				if readErr != nil || !ok || after["ok"] != true {
					f.set(LoginFailed, map[string]any{"ok": false, "error": "wx-dump account status unavailable after confirmation"})
					return
				}
				change := AccountLoginChangeResult(nil, after, check.OpenID)
				if change.Status != AccountChangeOK {
					f.set(LoginFailed, map[string]any{"ok": false, "error": "wx-dump did not confirm the selected account", "change": change})
					return
				}
				for _, field := range []string{"identity", "provider", "provider_name", "nickname", "openid"} {
					if value := publicString(after, field); value != "" {
						detail[field] = value
					}
				}
				detail["change"] = change
				f.set(LoginSaved, detail)
				return
			case "cancelled":
				f.set(LoginCancelled, nil)
				return
			case "expired":
				f.set(LoginExpired, nil)
				return
			}
			select {
			case <-runCtx.Done():
			case <-time.After(m.sidecarPollInterval()):
			}
		}
	}()
	select {
	case <-qrReady:
	case <-f.done:
	case <-ctx.Done():
	}
	return f.view(), nil
}

func (m *manager) sidecarPollInterval() time.Duration {
	if m.deps.PollInterval > 0 {
		return m.deps.PollInterval
	}
	return 500 * time.Millisecond
}
