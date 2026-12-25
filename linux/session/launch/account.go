package launch

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"wmpf-lab/session/account"
)

const (
	accountAppstoreBufferPath = "/pc_yyb_auth/pcyyb_get_wx_login_buffer_auth"
	accountGameAssistBuffer   = "/v3/syzs_get_wx_login_buffer_auth"
	accountGameAssistKey      = "b33c215aeed11ecafdd81f1aaafee732"
	gameAssistHostAppID       = "wxef99873dbfab493c"
)

// SessionFromAccount maps a loaded wx-dump account to launch credentials.
func SessionFromAccount(acct *account.Account) Session {
	if acct == nil {
		return Session{}
	}
	sess := Session{
		Cookie:       acct.CookieHeader(),
		GUID:         acct.Pairs["guid"],
		OpenID:       acct.OpenID,
		DeviceKey:    acct.Device,
		AccessToken:  acct.Credentials.AccessToken,
		RefreshToken: acct.Credentials.RefreshToken,
		LoginType:    acct.Credentials.LoginType,
		Scope:        acct.Credentials.Scope,
		LoginBuffer:  acct.LaunchTicket(),
		Provider:     account.CanonicalProvider(acct.Provider),
		LoginKey:     acct.Pairs["loginkey"],
		ClientGUID:   acct.Pairs["client_guid"],
	}
	if sess.DeviceKey == "" {
		sess.DeviceKey = account.DefaultDevice
	}
	if n, err := strconv.ParseInt(strings.TrimSpace(acct.Pairs["account_id"]), 10, 64); err == nil {
		sess.AccountID = n
	}
	if sess.GUID == "" {
		sess.GUID = sess.ClientGUID
	}
	return sess
}

func requireAccountProvider(provider string) error {
	switch account.CanonicalProvider(provider) {
	case account.ProviderAppstore, account.ProviderPcmgr, account.ProviderGameAssist:
		return nil
	case account.ProviderQbbrowser:
		return errors.New("QQ 浏览器账号的票据属于 QQ 浏览器宿主，无法用于启动小程序；请切换到应用宝账号")
	default:
		return fmt.Errorf("渠道 %s 的账号不能用于启动小程序；请切换到应用宝账号", provider)
	}
}

func hasAccountScope(scope string) bool {
	scope = strings.TrimSpace(scope)
	if scope == "" {
		return true
	}
	for _, item := range strings.Split(strings.ReplaceAll(scope, "%2C", ","), ",") {
		if strings.TrimSpace(item) == requiredPCSDKScope {
			return true
		}
	}
	return false
}

// MintForAccount prepares launch configuration and a one-time login ticket
// from a wx-dump account. It is the account-mode equivalent of Mint.
func (c *Client) MintForAccount(ctx context.Context, acct *account.Account, appID, entry string) (Result, error) {
	return c.mintAccount(ctx, acct, appID, entry, true)
}

// MintLaunchForAccount prepares only the launch configuration and metadata;
// the caller may fetch the one-time ticket later with LoginTicketForAccount.
func (c *Client) MintLaunchForAccount(ctx context.Context, acct *account.Account, appID, entry string) (Result, error) {
	return c.mintAccount(ctx, acct, appID, entry, false)
}

func (c *Client) mintAccount(ctx context.Context, acct *account.Account, appID, entry string, includeTicket bool) (Result, error) {
	if acct == nil {
		return Result{}, errors.New("账号为空")
	}
	if !ValidAppID(appID) || len(entry) > maxEntryBytes {
		return Result{}, errors.New("invalid appid or entry path")
	}
	if err := requireAccountProvider(acct.Provider); err != nil {
		return Result{}, err
	}
	provider := account.CanonicalProvider(acct.Provider)
	session := SessionFromAccount(acct)
	if !hasAccountScope(session.Scope) {
		return Result{}, errors.New("PCSDK authorization required (missing snsapi_runtime_pcsdk scope)")
	}
	hostID := hostAppID
	var env Envelope
	listing := Listing{AppID: appID, State: "listed", Listed: true, Detail: map[string]any{}}

	if provider == account.ProviderPcmgr {
		var err error
		env, hostID, err = c.pcmgrFetchLaunchData(ctx, session, appID, entry)
		if err != nil {
			return Result{}, err
		}
		// App Store detail is optional display metadata for PC Manager.
		if detail, derr := c.post(ctx, session, pathAppDetail, map[string]any{
			"env_info": map[string]any{"guid": session.GUID, "media_channel": hostScene},
			"pkg_name": appID,
		}, businessMain, "", ""); derr == nil {
			if info := appInfoFor(detail, appID); info != nil {
				listing.AppName, _ = info["app_name"].(string)
				listing.GameType = integer(info["game_type"])
				listing.Detail = info
			}
		}
		if listing.GameType != 2 && listing.GameType != 3 {
			listing.GameType = 3
		}
	} else {
		if provider == account.ProviderGameAssist {
			hostID = gameAssistHostAppID
		}
		var err error
		listing, err = c.ClassifyApp(ctx, session, appID)
		if err != nil {
			return Result{}, err
		}
		if listing.State != "listed" {
			if listing.State == "unlisted" {
				return Result{}, fmt.Errorf("小程序当前不能直启（unlisted）：未收录目标需由运行时通过 bridge_appid 二跳启动")
			}
			return Result{}, fmt.Errorf("小程序当前不能直启（%s）", listing.State)
		}
		encryptPayload := map[string]any{"app_id": appID, "entry_url": entry, "host_scene": hostScene}
		encrypted, err := c.post(ctx, session, pathEncryptLaunch, encryptPayload, businessMain, encryptAccessKey, encryptAccessSalt)
		if err != nil {
			return Result{}, err
		}
		env, err = parseEnvelope(object(encrypted["encrypt_param"]))
		if err != nil {
			return Result{}, err
		}
	}

	cfg, f27, err := BuildConfigForHost(appID, hostID, env)
	if err != nil {
		return Result{}, err
	}
	ticket := ""
	if includeTicket {
		if provider == account.ProviderPcmgr {
			ticket, err = c.pcmgrFetchLoginBuffer(ctx, session)
		} else {
			ticket, err = c.mintAccountTicket(ctx, session, provider)
		}
		if err != nil {
			return Result{}, err
		}
		if decoded, derr := base64.StdEncoding.Strict().DecodeString(ticket); derr != nil || len(decoded) == 0 {
			return Result{}, errors.New("登录票据格式无效")
		}
	}
	cfgSum := sha256.Sum256(cfg)
	meta := Metadata{
		AppID:        appID,
		AppName:      listing.AppName,
		GameType:     listing.GameType,
		ListingState: listing.State,
		EntryEmpty:   entry == "",
		MintedAt:     c.currentTime().Format("2006-01-02 15:04:05"),
		ConfigBytes:  len(cfg),
		Field27Bytes: len(f27),
		ConfigSHA256: hex.EncodeToString(cfgSum[:]),
		Provider:     provider,
	}
	return Result{Config: cfg, Field27: f27, Meta: meta, Session: session}, nil
}

// LoginTicketForAccount fetches a fresh one-time runtime login ticket for a
// wx-dump account (PC Manager 20138, App Store login-buffer endpoint).
func (c *Client) LoginTicketForAccount(ctx context.Context, acct *account.Account) (string, error) {
	if acct == nil {
		return "", errors.New("账号为空")
	}
	if err := requireAccountProvider(acct.Provider); err != nil {
		return "", err
	}
	provider := account.CanonicalProvider(acct.Provider)
	session := SessionFromAccount(acct)
	var ticket string
	var err error
	if provider == account.ProviderPcmgr {
		ticket, err = c.pcmgrFetchLoginBuffer(ctx, session)
	} else {
		ticket, err = c.mintAccountTicket(ctx, session, provider)
	}
	if err != nil {
		return "", err
	}
	if decoded, derr := base64.StdEncoding.Strict().DecodeString(ticket); derr != nil || len(decoded) == 0 {
		return "", errors.New("登录票据格式无效")
	}
	return ticket, nil
}

func (c *Client) mintAccountTicket(ctx context.Context, session Session, provider string) (string, error) {
	openID := strings.TrimSpace(session.OpenID)
	if openID == "" {
		return "", errors.New("账号缺少 openid")
	}
	endpoint := accountAppstoreBufferPath
	business, key, userType := businessAuth, authAccessKey, 0
	if provider == account.ProviderGameAssist {
		endpoint, business, key, userType = accountGameAssistBuffer, "syzslogin_auth", accountGameAssistKey, 1
	}
	payload := map[string]any{
		"extInfo": map[string]any{
			"listS": map[string]any{
				"unionid":      map[string]any{"value": []any{openID}},
				"user_id":      map[string]any{"value": []any{openID}},
				"access_token": map[string]any{"value": []string{session.AccessToken}},
			},
			"listI": map[string]any{"user_type": map[string]any{"value": []int{userType}}},
		},
	}
	res, err := c.post(ctx, session, endpoint, payload, business, key, "")
	if err != nil {
		return "", err
	}
	candidates := []any{
		object(object(object(res["ext_info"])["list_s"])["login_buffer"])["value"],
		object(object(object(res["extInfo"])["listS"])["login_buffer"])["value"],
		object(object(object(res["extInfo"])["list_s"])["login_buffer"])["value"],
		object(object(object(res["ext_info"])["listS"])["login_buffer"])["value"],
	}
	for _, raw := range candidates {
		if values, ok := raw.([]any); ok && len(values) > 0 {
			if ticket := text(values[0]); ticket != "" {
				return ticket, nil
			}
		}
	}
	return "", errors.New("登录票据响应缺少 login_buffer")
}

func (c *Client) pcmgrFetchLoginBuffer(ctx context.Context, session Session) (string, error) {
	guid, _, err := pcmgrSessionCreds(session)
	if err != nil {
		return "", err
	}
	guidText := strings.ToLower(strings.TrimSpace(session.ClientGUID))
	request := pcmgrPBVarint(1, uint64(session.AccountID))
	request = append(request, pcmgrPBField(2, []byte(session.LoginKey))...)
	request = append(request, pcmgrPBField(3, []byte(guidText))...)
	raw, err := c.pcmgrCallNative(ctx, pcmgrCmdLoginBuffer, guid, request)
	if err != nil {
		return "", err
	}
	message, err := parsePCMgrPBMessage(raw)
	if err != nil {
		return "", err
	}
	if code, ok := message.ints[1]; ok && code != 0 {
		return "", fmt.Errorf("PC Manager login buffer rejected (code %d)", code)
	}
	buffer := message.text(3)
	if buffer == "" {
		return "", errors.New("PC Manager login buffer response has no ticket")
	}
	decoded, err := base64.StdEncoding.Strict().DecodeString(buffer)
	if err != nil || len(decoded) == 0 {
		return "", errors.New("PC Manager ticket base64 invalid")
	}
	ticket, err := parsePCMgrPBMessage(decoded)
	if err != nil {
		return "", err
	}
	if ticket.text(1) == "" || ticket.text(2) == "" || ticket.text(3) != pcmgrTicketHostAppID {
		return "", errors.New("PC Manager ticket does not belong to the PC Manager host")
	}
	return buffer, nil
}

// ClassifyForAccount returns the app-store listing state for appID viewed
// through acct. PC Manager accounts are never gated by the App Store catalog
// and report listed.
func (c *Client) ClassifyForAccount(ctx context.Context, acct *account.Account, appID string) (Listing, error) {
	if acct == nil {
		return Listing{}, errors.New("账号为空")
	}
	if err := requireAccountProvider(acct.Provider); err != nil {
		return Listing{}, err
	}
	provider := account.CanonicalProvider(acct.Provider)
	if provider == account.ProviderPcmgr {
		return Listing{AppID: appID, State: "listed", Listed: true, Detail: map[string]any{}}, nil
	}
	session := SessionFromAccount(acct)
	return c.ClassifyApp(ctx, session, appID)
}
