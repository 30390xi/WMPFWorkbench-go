// Package account provides read-only access to the current wx-dump mirror.
package account

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	ProviderAppstore   = "appstore"
	ProviderPcmgr      = "pcmgr"
	ProviderGameAssist = "gameassist"
	ProviderQbbrowser  = "qbbrowser"
	DefaultDevice      = "default"
)

type Credentials struct {
	Provider      string         `json:"provider"`
	AccessToken   string         `json:"access_token"`
	OpenID        string         `json:"open_id"`
	RefreshToken  string         `json:"refresh_token"`
	LoginType     string         `json:"login_type"`
	Scope         string         `json:"scope"`
	ExpiresIn     int64          `json:"expires_in"`
	ExpiresAt     int64          `json:"expires_at"`
	RefreshedAt   int64          `json:"refreshed_at"`
	DeviceGUID    string         `json:"device_guid"`
	DeviceQimei36 string         `json:"device_qimei36"`
	Cookies       [][]string     `json:"cookies"`
	Extra         map[string]any `json:"extra"`
}

type rawSession struct {
	LoginBuffer  string      `json:"login_buffer"`
	LaunchBuffer string      `json:"launch_buffer"`
	ExpireTime   int64       `json:"expire_time"`
	Credentials  Credentials `json:"credentials"`
	UAL          Credentials `json:"ual"`
}

type rawAccount struct {
	NickName string     `json:"nick_name"`
	Avatar   string     `json:"avatar"`
	State    string     `json:"state"`
	OpenID   string     `json:"openid"`
	Identity string     `json:"identity"`
	Provider string     `json:"provider"`
	Device   string     `json:"device"`
	Session  rawSession `json:"session"`
}

// Account is one loaded wxapkg-dump account.
type Account struct {
	Provider    string
	Identity    string
	OpenID      string
	NickName    string
	Avatar      string
	State       string
	Device      string
	ExpireTime  int64
	Credentials Credentials
	Path        string

	LaunchBuffer string
	LoginBuffer  string
	Pairs        map[string]string
	Cookie       string
}

// CanonicalProvider normalizes sidecar channel spellings.
func CanonicalProvider(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", ProviderAppstore, "yyb", "应用宝":
		return ProviderAppstore
	case "game_assist", ProviderGameAssist:
		return ProviderGameAssist
	case ProviderPcmgr:
		return ProviderPcmgr
	case ProviderQbbrowser, "qq", "qqbrowser":
		return ProviderQbbrowser
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// DefaultStoreDir resolves the wxapkg-dump account directory on Linux:
// WXAPKG_REMOTE_HOME, then $WMPF_PROFILE/wx-dump, then ~/.wmpf-lab/wx-dump.
func DefaultStoreDir() string {
	if v := strings.TrimSpace(os.Getenv("WXAPKG_REMOTE_HOME")); v != "" {
		return v
	}
	profile := strings.TrimSpace(os.Getenv("WMPF_PROFILE"))
	if profile == "" {
		if home, err := os.UserHomeDir(); err == nil {
			profile = filepath.Join(home, ".wmpf-lab")
		}
	}
	if profile != "" {
		return filepath.Join(profile, "wx-dump")
	}
	return "wx-dump"
}

// ResolveFile supports store directories and explicit mirror paths. A JSON
// filename is preserved for validation, never silently redirected to a sibling.
func ResolveFile(storeOrFile string) string {
	path := strings.TrimSpace(storeOrFile)
	if path == "" {
		path = DefaultStoreDir()
	}
	path = filepath.Clean(path)
	if strings.EqualFold(filepath.Ext(path), ".json") {
		if st, err := os.Stat(path); err != nil || !st.IsDir() {
			return path
		}
	}
	return filepath.Join(path, "account.json")
}

// StoreDir returns the directory holding account.json.
func StoreDir(storeOrFile string) string {
	return filepath.Dir(ResolveFile(storeOrFile))
}

func (c Credentials) hasValues() bool {
	return c.AccessToken != "" || c.OpenID != "" || c.RefreshToken != "" || c.Scope != "" || len(c.Cookies) > 0 || c.Provider != ""
}

func readRawFile(path string) (rawAccount, int, bool, error) {
	if filepath.Base(path) != "account.json" {
		return rawAccount{}, 0, false, errors.New("expected a wx-dump directory or its account.json mirror")
	}
	if st, err := os.Lstat(path); err == nil && !st.Mode().IsRegular() {
		return rawAccount{}, 0, false, errors.New("wx-dump account mirror must be a regular file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return rawAccount{}, 0, false, errors.New("授权账号文件不存在，请先扫码登录")
		}
		return rawAccount{}, 0, false, err
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(data, &probe); err != nil || probe == nil {
		return rawAccount{}, 0, false, errors.New("wx-dump 账号文件损坏")
	}
	var schema int
	// Existing Windows mirrors also use schema 3. Only wx-dump writes records.
	if rawSchema, ok := probe["schema"]; ok {
		if json.Unmarshal(rawSchema, &schema) != nil || schema < 1 || schema > 3 {
			return rawAccount{}, 0, false, errors.New("unsupported wx-dump account schema")
		}
	}
	if inner, ok := probe["account"]; ok {
		var rec rawAccount
		if err := json.Unmarshal(inner, &rec); err != nil {
			return rawAccount{}, 0, false, errors.New("wx-dump 账号文件损坏")
		}
		return rec, schema, true, nil
	}
	var rec rawAccount
	if err := json.Unmarshal(data, &rec); err != nil {
		return rawAccount{}, 0, false, errors.New("wx-dump 账号文件损坏")
	}
	return rec, 0, false, nil
}

func fromRaw(path string, rec rawAccount) (*Account, error) {
	creds := rec.Session.Credentials
	if !creds.hasValues() {
		creds = rec.Session.UAL
	}
	provider := CanonicalProvider(rec.Provider)
	if strings.TrimSpace(rec.Provider) == "" && strings.TrimSpace(creds.Provider) != "" {
		provider = CanonicalProvider(creds.Provider)
	}
	openID := strings.TrimSpace(creds.OpenID)
	if openID == "" {
		openID = strings.TrimSpace(rec.OpenID)
	}
	identity := strings.TrimSpace(rec.Identity)
	if identity == "" {
		identity = openID
	}
	if identity == "" {
		return nil, errors.New("wx-dump 账号未登录")
	}
	launchBuffer := strings.TrimSpace(rec.Session.LaunchBuffer)
	loginBuffer := strings.TrimSpace(rec.Session.LoginBuffer)
	effectiveBuffer := launchBuffer
	if effectiveBuffer == "" {
		effectiveBuffer = loginBuffer
	}
	if effectiveBuffer == "" {
		return nil, errors.New("授权账号缺少启动票据，请重新登录")
	}
	device := strings.TrimSpace(rec.Device)
	if device == "" {
		device = DefaultDevice
	}
	expire := rec.Session.ExpireTime
	if expire <= 0 && creds.ExpiresIn > 0 {
		expire = time.Now().Unix() + creds.ExpiresIn
	}
	creds.OpenID = openID
	creds.Scope = strings.Trim(strings.TrimSpace(creds.Scope), `"`)
	acct := &Account{
		Provider:     provider,
		Identity:     identity,
		OpenID:       openID,
		NickName:     rec.NickName,
		Avatar:       rec.Avatar,
		State:        rec.State,
		Device:       device,
		ExpireTime:   expire,
		Credentials:  creds,
		Path:         path,
		LaunchBuffer: launchBuffer,
		LoginBuffer:  loginBuffer,
	}
	acct.buildPairs()
	return acct, nil
}

func pairValue(v any) string {
	switch n := v.(type) {
	case string:
		s := strings.TrimSpace(n)
		if s == "<nil>" {
			return ""
		}
		return s
	case float64:
		return strconv.FormatInt(int64(n), 10)
	case int64:
		return strconv.FormatInt(n, 10)
	case int:
		return strconv.Itoa(n)
	case json.Number:
		return n.String()
	}
	return ""
}

func (a *Account) buildPairs() {
	pairs := map[string]string{}
	for _, kv := range a.Credentials.Cookies {
		if len(kv) != 2 || strings.TrimSpace(kv[0]) == "" {
			continue
		}
		v, err := url.PathUnescape(kv[1])
		if err != nil {
			v = kv[1]
		}
		pairs[kv[0]] = v
	}
	set := func(key, value string) {
		if strings.TrimSpace(value) != "" {
			pairs[key] = value
		}
	}
	set("openid", a.OpenID)
	set("accesstoken", a.Credentials.AccessToken)
	set("refreshtoken", a.Credentials.RefreshToken)
	set("logintype", a.Credentials.LoginType)
	set("scope", a.Credentials.Scope)
	set("device_key", a.Device)
	set("provider", a.Provider)
	set("identity", a.Identity)
	for _, key := range []string{"account_id", "loginkey", "client_guid"} {
		if v, ok := a.Credentials.Extra[key]; ok {
			if s := pairValue(v); s != "" {
				pairs[key] = s
			}
		}
	}
	// Older Linux logins nested the PC Manager fields under
	// extra.yyb_credentials.pcmgr; read them as a fallback so an already
	// saved account still launches without rescanning.
	if yyb, ok := a.Credentials.Extra["yyb_credentials"].(map[string]any); ok {
		if pc, ok := yyb["pcmgr"].(map[string]any); ok {
			for _, key := range []string{"account_id", "loginkey", "client_guid"} {
				if pairs[key] == "" {
					if s := pairValue(pc[key]); s != "" {
						pairs[key] = s
					}
				}
			}
		}
	}
	set("guid", a.Credentials.DeviceGUID)
	if pairs["guid"] == "" {
		pairs["guid"] = pairs["client_guid"]
	}
	a.Pairs = pairs
	keys := make([]string, 0, len(pairs))
	for k, v := range pairs {
		if v != "" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+url.PathEscape(pairs[k]))
	}
	a.Cookie = strings.Join(parts, "; ")
}

// Load reads the active account.json from a store or file.
func Load(storeOrFile string) (*Account, error) {
	path := ResolveFile(storeOrFile)
	rec, _, _, err := readRawFile(path)
	if err != nil {
		return nil, err
	}
	return fromRaw(path, rec)
}

// LoadFor asserts an optional identity against the current mirror. Only
// wx-dump can select a different account; remembered files are not fallbacks.
func LoadFor(storeOrFile, accountID string) (*Account, error) {
	acct, err := Load(storeOrFile)
	if err != nil {
		return nil, err
	}
	if id := strings.TrimSpace(accountID); id != "" && !acct.matches(id) {
		return nil, errors.New("requested account is not selected in wx-dump")
	}
	return acct, nil
}

func (a *Account) matches(id string) bool {
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	if id == a.Identity || id == a.OpenID || id == a.Provider+":"+a.OpenID {
		return true
	}
	if a.Credentials.Extra != nil {
		if v, ok := a.Credentials.Extra["account_id"]; ok && strings.TrimSpace(fmt.Sprint(v)) == id {
			return true
		}
	}
	return false
}

// LaunchTicket returns launch_buffer, falling back to the legacy login_buffer.
func (a *Account) LaunchTicket() string {
	if strings.TrimSpace(a.LaunchBuffer) != "" {
		return a.LaunchBuffer
	}
	return a.LoginBuffer
}

// CookieHeader returns the encoded cookie header for this account.
func (a *Account) CookieHeader() string { return a.Cookie }

// ProfileScope returns a stable runtime-profile suffix for non-appstore
// accounts; App Store accounts keep the default profile.
func (a *Account) ProfileScope() string {
	if a == nil {
		return ""
	}
	identity := strings.TrimSpace(a.Identity)
	if identity == "" {
		identity = strings.TrimSpace(a.OpenID)
	}
	if identity == "" {
		if v, ok := a.Pairs["account_id"]; ok {
			identity = strings.TrimSpace(v)
		}
	}
	return ProfileScopeFor(a.Provider, identity)
}

// ProfileScopeFor computes the runtime-profile suffix from public account
// metadata, without reading any stored account record.
func ProfileScopeFor(provider, identity string) string {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" || provider == ProviderAppstore {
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

type Info struct {
	RemoteHome       string `json:"remote_home"`
	AccountFile      string `json:"account_file"`
	Exists           bool   `json:"exists"`
	Schema           int    `json:"schema"`
	State            string `json:"state"`
	OpenID           string `json:"openid"`
	NickName         string `json:"nickname"`
	Provider         string `json:"provider,omitempty"`
	Identity         string `json:"identity,omitempty"`
	HasAccessToken   bool   `json:"has_access_token"`
	HasRefreshToken  bool   `json:"has_refresh_token"`
	HasLoginBuffer   bool   `json:"has_login_buffer"`
	HasLaunchBuffer  bool   `json:"has_launch_buffer"`
	ExpiresIn        int64  `json:"expires_in"`
	ExpiresAtMissing bool   `json:"expires_at_missing"`
	ParseError       string `json:"parse_error,omitempty"`
}

// Inspect returns a non-sensitive summary of the account store.
func Inspect(storeOrFile string) Info {
	file := ResolveFile(storeOrFile)
	out := Info{RemoteHome: filepath.Dir(file), AccountFile: file, ExpiresAtMissing: true}
	rec, schema, _, err := readRawFile(file)
	if err != nil {
		if !strings.Contains(err.Error(), "不存在") {
			out.ParseError = err.Error()
		}
		return out
	}
	out.Exists = true
	out.Schema = schema
	out.State = rec.State
	out.OpenID = rec.OpenID
	out.NickName = rec.NickName
	out.Provider = CanonicalProvider(rec.Provider)
	out.Identity = rec.Identity
	c := rec.Session.Credentials
	if !c.hasValues() {
		c = rec.Session.UAL
	}
	if out.OpenID == "" {
		out.OpenID = c.OpenID
	}
	out.HasAccessToken = c.AccessToken != ""
	out.HasRefreshToken = c.RefreshToken != ""
	out.HasLoginBuffer = strings.TrimSpace(rec.Session.LoginBuffer) != ""
	out.HasLaunchBuffer = strings.TrimSpace(rec.Session.LaunchBuffer) != ""
	out.ExpiresIn = c.ExpiresIn
	if rec.Session.ExpireTime > 0 || c.ExpiresIn <= 0 {
		out.ExpiresAtMissing = false
	}
	return out
}
