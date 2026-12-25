// Package catalog implements online mini-program search, YingYongBao app detail
// lookup, and an offline local package index across WMPF runtime roots.
//
// Parts of the YingYongBao search and local indexing logic are ported from
// WMPFWorkbench-go (https://github.com/yiyihuohuo/WMPFWorkbench-go, commit
// 332200d), native/internal/catalog/ and native/internal/app/.
// Copyright 2026 Huo. Licensed under the Apache License, Version 2.0.
package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"wmpf-lab/session/launch"
)

// AppIDPattern matches a WeChat mini-program AppID ("wx" + 16 lowercase hex).
var AppIDPattern = regexp.MustCompile(`^wx[0-9a-f]{16}$`)

// ValidAppID reports whether id is a syntactically valid mini-program AppID.
func ValidAppID(id string) bool {
	return AppIDPattern.MatchString(id)
}

// Root identifies one WMPF runtime root directory (the directory holding
// users/<uid>/applet/...).
type Root struct {
	Label string `json:"label"`
	Path  string `json:"path"`
}

// Package describes one on-disk .wxapkg file discovered under a runtime root.
type Package struct {
	AppID     string `json:"appid"`
	Version   string `json:"version"`
	File      string `json:"file"`
	Kind      string `json:"kind"` // "main", "subpackage", "plugin", or "package"
	Bytes     int64  `json:"bytes"`
	Format    string `json:"format"` // "encrypted", "plain", or "unknown"
	Magic     string `json:"magic"`
	Encrypted bool   `json:"encrypted"`
	FileCount int    `json:"file_count,omitempty"`
	Source    string `json:"source"`
	Path      string `json:"path"`
	ModTime   string `json:"mod_time,omitempty"`
}

// PublicLib describes a shared base-library package under applet/publicLib/<ver>/.
type PublicLib struct {
	Version   string `json:"version"`
	File      string `json:"file"`
	Bytes     int64  `json:"bytes"`
	Format    string `json:"format"`
	Encrypted bool   `json:"encrypted"`
	Source    string `json:"source"`
	Path      string `json:"path"`
	ModTime   string `json:"mod_time,omitempty"`
}

// Library describes one decoded codecache base-library entry under applet/codecache/.
type Library struct {
	MD5       string `json:"md5"`
	Version   string `json:"version"`
	RealName  string `json:"real_name"`
	Source    string `json:"source"`
	Path      string `json:"path"`
	Bytes     int64  `json:"bytes"`
	Plaintext bool   `json:"plaintext"`
}

// IndexedApp is one mini-program entry persisted in <work>/catalog/index.json.
type IndexedApp struct {
	AppID           string         `json:"appid"`
	Name            *string        `json:"name"`
	Names           []string       `json:"names,omitempty"`
	NameSource      string         `json:"name_source,omitempty"`
	Sources         []string       `json:"sources"`
	Packages        []Package      `json:"packages"`
	Versions        []string       `json:"versions"`
	SubpackageFiles []string       `json:"subpackage_files"`
	PackageCount    int            `json:"package_count"`
	MainCount       int            `json:"main_count"`
	SubpackageCount int            `json:"subpackage_count"`
	PluginCount     int            `json:"plugin_count"`
	PkgBytes        int64          `json:"pkg_bytes"`
	PkgEncryptedAll *bool          `json:"pkg_encrypted_all"`
	LocalFiles      int            `json:"local_files,omitempty"`
	LocalBytes      int64          `json:"local_bytes,omitempty"`
	LocalGroups     map[string]int `json:"local_groups,omitempty"`
	IconGlob        string         `json:"icon_glob,omitempty"`
	FirstSeen       string         `json:"first_seen,omitempty"`
	LastUsed        string         `json:"last_used,omitempty"`
	ListingState    string         `json:"listing_state,omitempty"`
	ListingReason   string         `json:"listing_reason,omitempty"`
	Listed          *bool          `json:"listed,omitempty"`
	GameType        int            `json:"game_type,omitempty"`
}

// Index is the top-level document stored at <work>/catalog/index.json.
type Index struct {
	GeneratedAt string               `json:"generated_at"`
	Roots       []Root               `json:"roots"`
	Sources     [][2]string          `json:"sources"`
	AppCount    int                  `json:"app_count"`
	Apps        []IndexedApp         `json:"apps"`
	PublicLibs  []PublicLib          `json:"public_libs"`
	BaseLibs    map[string][]Library `json:"base_libs"`
}

// WechatApplet is one entry returned by WeChat-native search (such as the live
// runtime's XWeb.SearchApplets command).
type WechatApplet struct {
	AppID    string         `json:"appid"`
	Name     string         `json:"name"`
	Username string         `json:"username,omitempty"`
	Desc     string         `json:"desc,omitempty"`
	Icon     string         `json:"icon,omitempty"`
	Refer    string         `json:"refer,omitempty"`
	Kind     string         `json:"kind,omitempty"`
	Extra    map[string]any `json:"extra,omitempty"`
}

// WechatSearchResult matches the result_schema of XWeb.SearchApplets:
// {"applets": [...], "keyword": "...", "search_id": "...", "total": N}.
type WechatSearchResult struct {
	Keyword  string         `json:"keyword,omitempty"`
	SearchID string         `json:"search_id,omitempty"`
	Total    int            `json:"total,omitempty"`
	Applets  []WechatApplet `json:"applets"`

	// Optional diagnostics from the wx-search sidecar payload.
	CacheSeconds any    `json:"cache_seconds,omitempty"`
	Stage        string `json:"stage,omitempty"`
	Code         any    `json:"code,omitempty"`
	Session      string `json:"session,omitempty"`
}

// AppletSearcher queries a configured WeChat mini-program search provider.
type AppletSearcher interface {
	SearchApplets(ctx context.Context, keyword string) (*WechatSearchResult, error)
}

// AvailableAppletSearcher optionally reports whether its backend is usable.
// Providers without it are assumed available.
type AvailableAppletSearcher interface {
	Available() bool
	UnavailableReason() string
}

// ScopedAppletSearcher optionally accepts the request limit and the active
// host appid (used by the wx-search --limit/--appid flags).
type ScopedAppletSearcher interface {
	SearchAppletsScoped(ctx context.Context, keyword string, limit int, appid string) (*WechatSearchResult, error)
}

// AppletSearcherFunc adapts a function to AppletSearcher.
type AppletSearcherFunc func(ctx context.Context, keyword string) (*WechatSearchResult, error)

// SearchApplets calls f.
func (f AppletSearcherFunc) SearchApplets(ctx context.Context, keyword string) (*WechatSearchResult, error) {
	return f(ctx, keyword)
}

// SessionProvider returns a logged-in YingYongBao *launch.Session for online
// catalog endpoints (search_mini_programs source=yyb and get_app_detail).
type SessionProvider interface {
	Session(ctx context.Context) (*launch.Session, error)
}

// SessionProviderFunc adapts a function to SessionProvider.
type SessionProviderFunc func(ctx context.Context) (*launch.Session, error)

// Session calls f.
func (f SessionProviderFunc) Session(ctx context.Context) (*launch.Session, error) {
	return f(ctx)
}

// Deps supplies the runtime paths, workspace directory, and optional online
// collaborators required by catalog.Register / catalog.NewService.
type Deps struct {
	// SearchScope returns the current public wx-dump selection revision.
	SearchScope func(context.Context) string
	// Roots lists the WMPF runtime data directories to scan for local packages,
	// materials, codecache libraries, and publicLib packages.
	Roots []Root

	// WorkDir is the writable state directory. The package persists
	// <WorkDir>/catalog/index.json and <WorkDir>/catalog/search_cache.json.
	WorkDir string

	// Session supplies a logged-in YingYongBao session for online YYB search
	// and get_app_detail listing lookup. When nil, offline operations continue
	// to work and online calls degrade gracefully.
	Session SessionProvider

	// LaunchClient optionally overrides the *launch.Client used by
	// get_app_detail (defaults to launch.New()).
	LaunchClient *launch.Client

	// OnlineClient optionally overrides the HTTP client used for YingYongBao
	// keyword search (defaults to NewOnlineClient(Session)).
	OnlineClient *OnlineClient

	// AppletSearcher enables source="wechat". Without a provider, explicit
	// requests report grade="unavailable" without falling back to another source.
	AppletSearcher AppletSearcher

	// ActiveAppID optionally resolves the active appid when get_app_detail is
	// called without an explicit appid.
	ActiveAppID func(ctx context.Context, sessionID string) string

	// UnpackedDir optionally resolves an existing unpacked source directory for
	// an appid (surfaced in get_app_detail's source_readiness.l2_full_export).
	// When nil, <WorkDir>/wxapkg/<appid> is inspected when present.
	UnpackedDir func(appID string) string

	// CacheTTL overrides the online search cache TTL (defaults to 10 minutes).
	CacheTTL time.Duration
}

// ParseXWebSearchResult parses a raw JSON result payload from XWeb.SearchApplets
// into a normalized WechatSearchResult. It accepts both direct result objects
// and JSON-RPC envelopes {"result": {...}}.
func ParseXWebSearchResult(raw json.RawMessage) (*WechatSearchResult, error) {
	var top map[string]any
	if err := json.Unmarshal(raw, &top); err != nil || top == nil {
		return nil, errors.New("invalid XWeb.SearchApplets JSON")
	}
	if inner, ok := top["result"].(map[string]any); ok {
		top = inner
	}
	res := &WechatSearchResult{
		Keyword:  strVal(top["keyword"]),
		SearchID: strVal(top["search_id"]),
		Total:    intVal(top["total"]),
		Applets:  []WechatApplet{},
	}
	list, ok := top["applets"].([]any)
	if !ok {
		if items, ok2 := top["items"].([]any); ok2 {
			list = items
		}
	}
	for _, entry := range list {
		m, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		appID := firstNonEmpty(m, "appid", "app_id", "appId", "pkg_name")
		name := firstNonEmpty(m, "name", "nick_name", "nickname", "nickName", "app_name", "title")
		username := firstNonEmpty(m, "username", "user_name", "userName")
		desc := firstNonEmpty(m, "desc", "description", "signature", "intro", "brief")
		icon := firstNonEmpty(m, "icon", "icon_url", "iconUrl", "head_img_url", "headImgUrl", "avatar")
		refer := firstNonEmpty(m, "refer", "refer_text", "usage_desc", "sub_title")
		kind := firstNonEmpty(m, "kind")
		if kind == "" {
			kind = "mini_program"
		}
		res.Applets = append(res.Applets, WechatApplet{
			AppID:    appID,
			Name:     name,
			Username: username,
			Desc:     desc,
			Icon:     icon,
			Refer:    refer,
			Kind:     kind,
		})
	}
	if res.Total <= 0 {
		res.Total = len(res.Applets)
	}
	return res, nil
}

func parseCookiePairs(raw string) map[string]string {
	pairs := map[string]string{}
	for _, part := range strings.Split(raw, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		k = strings.ToLower(strings.TrimSpace(k))
		if !ok || k == "" {
			continue
		}
		if _, exists := pairs[k]; exists {
			continue
		}
		v = strings.Trim(strings.TrimSpace(v), `"`)
		if decoded, err := url.PathUnescape(v); err == nil {
			v = decoded
		}
		pairs[k] = v
	}
	return pairs
}

func buildCookieHeader(pairs map[string]string) string {
	keys := []string{"guid", "openid", "accesstoken", "refreshtoken", "logintype", "scope"}
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		if v := pairs[k]; v != "" {
			parts = append(parts, k+"="+percentEncode(v))
		}
	}
	return strings.Join(parts, "; ")
}

func percentEncode(value string) string {
	var b strings.Builder
	const hexChars = "0123456789ABCDEF"
	for _, c := range []byte(value) {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || strings.ContainsRune("-_.~", rune(c)) {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hexChars[c>>4])
			b.WriteByte(hexChars[c&15])
		}
	}
	return b.String()
}

func firstNonEmpty(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(strVal(m[k])); v != "" {
			return v
		}
	}
	return ""
}

func strVal(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	case float64:
		if x == float64(int64(x)) && x >= -1e15 && x <= 1e15 {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	default:
		return fmt.Sprint(v)
	}
}

func intVal(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i)
		}
	case string:
		if i, err := strconv.Atoi(strings.TrimSpace(n)); err == nil {
			return i
		}
	}
	return -1
}
