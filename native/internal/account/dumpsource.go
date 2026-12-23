package account

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"wmpfworkbench/internal/config"
)

// Dump account file: wxapkg-dump stores the full native iLink session
// (credentials + login_buffer) in <remote-home>/account.json with schema=2.
type dumpCredentials struct {
	AccessToken  string         `json:"access_token"`
	OpenID       string         `json:"open_id"`
	RefreshToken string         `json:"refresh_token"`
	LoginType    string         `json:"login_type"`
	Scope        string         `json:"scope"`
	ExpiresIn    int64          `json:"expires_in"`
	Cookies      [][]string     `json:"cookies"`
	Extra        map[string]any `json:"extra"`
}

type dumpAccountFile struct {
	Schema  int `json:"schema"`
	Account struct {
		NickName string `json:"nick_name"`
		Avatar   string `json:"avatar"`
		State    string `json:"state"`
		OpenID   string `json:"openid"`
		Identity string `json:"identity"` // channel-scoped account key (`appstore:<openid>`)
		Provider string `json:"provider"` // login channel
		Device   string `json:"device"`   // device_key used to mint the login buffer (wxapkg-dump uses "default")
		Session  struct {
			LoginBuffer  string          `json:"login_buffer"`
			LaunchBuffer string          `json:"launch_buffer"`
			ExpireTime   int64           `json:"expire_time"`
			Credentials  dumpCredentials `json:"credentials"`
			UAL          dumpCredentials `json:"ual"` // files written before channels existed
		} `json:"session"`
	} `json:"account"`
}

// credentials returns the token set, preferring the channel-aware field and
// falling back to the pre-channel `ual` object.
func (f dumpAccountFile) credentials() dumpCredentials {
	c := f.Account.Session.Credentials
	if c.AccessToken != "" || c.OpenID != "" || c.RefreshToken != "" || c.Scope != "" || len(c.Cookies) > 0 {
		return c
	}
	return f.Account.Session.UAL
}

// RemoteHome returns the active wxapkg-dump account home. Product code sets
// WXAPKG_REMOTE_HOME to a workbench-owned path before creating the client and
// starting the sidecar, so both sides read the same account.json.
func RemoteHome() string {
	if v := os.Getenv("WXAPKG_REMOTE_HOME"); v != "" {
		return v
	}
	base := os.Getenv("APPDATA")
	if base == "" {
		base, _ = os.UserHomeDir()
	}
	return filepath.Join(base, "wxapkg-dump", "remote")
}

func dumpRemoteHome() string { return RemoteHome() }

func readDumpAccount(cfg *config.Store) (map[string]any, map[string]any, error) {
	return readDumpAccountFile(filepath.Join(dumpRemoteHome(), "account.json"))
}

// An explicit identity is an assertion, never permission to bypass the
// sidecar's current selection by loading a remembered copy.
func readDumpAccountFor(cfg *config.Store, accountID string) (map[string]any, map[string]any, error) {
	env, creds, err := readDumpAccount(cfg)
	if err != nil {
		return nil, nil, err
	}
	if id := strings.TrimSpace(accountID); id != "" && !accountMatchesID(id, env, creds) {
		return nil, nil, errors.New("requested account is not selected in wx-dump")
	}
	return env, creds, nil
}

// accountMatchesID accepts every key a caller may hold: the channel identity
// (`pcmgr:42`), the openid, or either spelling of the sidecar's account row.
func accountMatchesID(id string, env, creds map[string]any) bool {
	if strings.TrimSpace(text(creds["openid"])) == id {
		return true
	}
	acc, _ := env["account"].(map[string]any)
	if acc == nil {
		return false
	}
	for _, key := range []string{"id", "identity", "openid"} {
		if strings.TrimSpace(text(acc[key])) == id {
			return true
		}
	}
	if provider := strings.TrimSpace(text(acc["provider"])); provider != "" {
		if provider+":"+strings.TrimSpace(text(acc["openid"])) == id {
			return true
		}
	}
	return false
}

// Decode the mirror consistently for diagnostics and normal reads. Keep the
// unversioned legacy shape but never guess the meaning of a newer schema.
func decodeDumpAccount(raw []byte) (dumpAccountFile, error) {
	var f dumpAccountFile
	var fields map[string]json.RawMessage
	invalid := errors.New("invalid wx-dump account record")
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return f, invalid
	}
	// Existing Windows mirrors also use schema 3. Only wx-dump writes records.
	if schema, ok := fields["schema"]; ok {
		if json.Unmarshal(schema, &f.Schema) != nil || f.Schema < 1 || f.Schema > 3 {
			return f, errors.New("unsupported wx-dump account schema")
		}
	}
	if inner, ok := fields["account"]; ok {
		raw = inner
	}
	if err := json.Unmarshal(raw, &f.Account); err != nil {
		return dumpAccountFile{}, invalid
	}
	return f, nil
}

func readDumpAccountFile(path string) (map[string]any, map[string]any, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, errors.New("授权账号文件不存在，请先扫码登录")
	}
	f, err := decodeDumpAccount(raw)
	if err != nil {
		return nil, nil, err
	}
	return dumpAccountMaps(f)
}

// dumpAccountMapsFromSnapshot converts an account snapshot returned by a
// launch lease into the env/creds maps the launch code consumes.
func dumpAccountMapsFromSnapshot(raw map[string]any) (map[string]any, map[string]any, error) {
	if raw == nil {
		return nil, nil, errors.New("授权账号未登录")
	}
	data, err := json.Marshal(map[string]any{"schema": 2, "account": raw})
	if err != nil {
		return nil, nil, errors.New("invalid wx-dump account record")
	}
	f, err := decodeDumpAccount(data)
	if err != nil {
		return nil, nil, err
	}
	return dumpAccountMaps(f)
}

func dumpAccountMaps(f dumpAccountFile) (map[string]any, map[string]any, error) {
	u := f.credentials()
	// The account key is channel-scoped; older files only carry the openid, and a
	// PC Manager account may have no WeChat openid at all.
	identity := strings.TrimSpace(f.Account.Identity)
	if identity == "" {
		identity = strings.TrimSpace(f.Account.OpenID)
	}
	if identity == "" {
		identity = strings.TrimSpace(u.OpenID)
	}
	if identity == "" {
		return nil, nil, errors.New("授权账号未登录")
	}
	// `login_buffer` is the one-shot ticket ManualAuth already redeemed. New
	// sidecars keep a second, untouched ticket in `launch_buffer`; older files
	// do not have it, so keep the legacy fallback until the account is renewed.
	launchBuffer := strings.TrimSpace(f.Account.Session.LaunchBuffer)
	if launchBuffer == "" {
		launchBuffer = strings.TrimSpace(f.Account.Session.LoginBuffer)
	}
	// Without a ticket there is nothing to launch with, whatever the token says.
	if launchBuffer == "" {
		return nil, nil, errors.New("授权账号缺少启动票据，请重新登录")
	}
	openID := strings.TrimSpace(u.OpenID)
	if openID == "" {
		openID = strings.TrimSpace(f.Account.OpenID)
	}
	deviceKey := strings.TrimSpace(f.Account.Device)
	if deviceKey == "" {
		deviceKey = "default" // wxapkg-dump hardcodes this when minting the buffer
	}
	expiresAt := f.Account.Session.ExpireTime
	if expiresAt <= 0 {
		expiresAt = time.Now().Unix() + u.ExpiresIn
	}
	provider := canonicalProvider(f.Account.Provider)
	creds := map[string]any{
		"openid": openID, "accesstoken": u.AccessToken, "refreshtoken": u.RefreshToken,
		"logintype": u.LoginType, "scope": strings.Trim(u.Scope, "\""), "appid": "wxd44977328b36e647",
		"nickname": f.Account.NickName, "expires_in": u.ExpiresIn,
		"expires_at": float64(expiresAt),
		"device_key": deviceKey,
		"provider":   provider, "identity": identity,
	}
	// PC Manager signs its native commands with these channel credentials; they
	// live in the sidecar's `extra` object rather than the OAuth token fields.
	for _, key := range []string{"account_id", "loginkey", "client_guid"} {
		if v := strings.TrimSpace(text(u.Extra[key])); v != "" {
			creds[key] = v
		}
	}
	pairs := map[string]string{}
	for _, kv := range u.Cookies {
		if len(kv) == 2 && kv[0] != "" {
			pairs[kv[0]] = kv[1]
		}
	}
	for k, v := range map[string]string{"openid": openID, "accesstoken": u.AccessToken,
		"refreshtoken": u.RefreshToken, "logintype": u.LoginType, "scope": strings.Trim(u.Scope, "\"")} {
		pairs[k] = v
	}
	chunks := []string{}
	for k, v := range pairs {
		if v != "" {
			chunks = append(chunks, k+"="+url.PathEscape(v))
		}
	}
	creds["cookie"] = strings.Join(chunks, "; ")
	creds["wxapp_openid"] = ""
	env := map[string]any{"credentials": creds, "login_buffer": launchBuffer, "launch_buffer": launchBuffer,
		"account": map[string]any{"id": identity, "openid": openID, "identity": identity,
			"provider": provider, "nickname": f.Account.NickName,
			"avatar": f.Account.Avatar, "status": f.Account.State}}
	return env, creds, nil
}

// canonicalProvider maps how the sidecar spells a channel to the id used by
// the channel registry and launch gates. The sidecar's channel enum serializes
// GameAssist as `game_assist`, while its id and identities use `gameassist`.
func canonicalProvider(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "game_assist", "gameassist":
		return "gameassist"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// ProfileScope returns a stable runtime-profile suffix for the selected dump
// account when its channel cannot share the default App Store profile. The
// WMPF runtime keeps the logged-in account in its profile; a forced
// ThirdAppLogin with a different account against a profile already logged in
// as another account is rejected with -10. App Store accounts return "" so they
// keep using the legacy default profile directory unchanged.
func (c *Client) ProfileScope(ctx context.Context) string {
	if c == nil {
		return ""
	}
	if c.Leases != nil {
		if provider, identity, err := c.Leases.SelectedAccountMeta(ctx); err == nil {
			return profileScopeFrom(provider, identity)
		}
	}
	if c.Config == nil {
		return ""
	}
	env, creds, err := readDumpAccount(c.Config)
	if err != nil {
		return ""
	}
	provider := strings.ToLower(strings.TrimSpace(text(creds["provider"])))
	if provider == "" || provider == "appstore" {
		return ""
	}
	identity := strings.TrimSpace(text(creds["identity"]))
	if identity == "" {
		if acc, _ := env["account"].(map[string]any); acc != nil {
			identity = strings.TrimSpace(text(acc["identity"]))
			if identity == "" {
				identity = strings.TrimSpace(text(acc["id"]))
			}
		}
	}
	if identity == "" {
		identity = strings.TrimSpace(text(creds["openid"]))
	}
	if identity == "" {
		identity = strings.TrimSpace(text(creds["account_id"]))
	}
	return profileScopeFrom(provider, identity)
}

func profileScopeFrom(provider, identity string) string {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" || provider == "appstore" {
		return ""
	}
	identity = strings.TrimSpace(identity)
	if identity == "" {
		return ""
	}
	scopeProvider := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, provider)
	sum := sha256.Sum256([]byte(provider + "\x00" + identity))
	return scopeProvider + "-" + hex.EncodeToString(sum[:8])
}

func (c *Client) dumpSessionFor(ctx context.Context, accountID string) (Session, error) {
	var env, creds map[string]any
	var err error
	if c != nil && c.Leases != nil {
		raw, _, leaseErr := c.Leases.LeaseAccount(ctx)
		if leaseErr != nil {
			return Session{}, leaseErr
		}
		env, creds, err = dumpAccountMapsFromSnapshot(raw)
		if err != nil {
			return Session{}, err
		}
		if id := strings.TrimSpace(accountID); id != "" && !accountMatchesID(id, env, creds) {
			return Session{}, errors.New("requested account is not selected in wx-dump")
		}
	} else {
		env, creds, err = readDumpAccountFor(c.Config, accountID)
		if err != nil {
			return Session{}, err
		}
	}
	pairs := map[string]string{}
	for _, part := range strings.Split(text(creds["cookie"]), ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if ok {
			pairs[k], _ = url.PathUnescape(v)
		}
	}
	for _, k := range []string{"openid", "accesstoken", "refreshtoken", "guid", "scope", "logintype", "device_key", "provider", "identity", "account_id", "loginkey", "client_guid"} {
		if v, ok := creds[k]; ok {
			pairs[k] = text(v)
		}
	}
	if pairs["guid"] == "" && pairs["client_guid"] != "" {
		pairs["guid"] = pairs["client_guid"]
	}
	chunks := []string{}
	for k, v := range pairs {
		if v != "" {
			chunks = append(chunks, k+"="+Percent(v))
		}
	}
	return Session{Cookie: strings.Join(chunks, "; "), Pairs: pairs,
		SDKToken: text(creds["accesstoken"]), SDKScope: text(creds["scope"]),
		LoginBuffer: text(env["login_buffer"])}, nil
}
