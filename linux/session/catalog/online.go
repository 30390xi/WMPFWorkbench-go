package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"wmpf-lab/session/launch"
)

const (
	// DefaultSearchEndpoint is the YingYongBao dynamicard keyword search URL.
	DefaultSearchEndpoint = "https://yybadaccess.3g.qq.com/v2/dynamicard_pcyyb?scene=search_result"

	// DefaultCacheTTL is the contract's 10-minute online search cache lifetime.
	DefaultCacheTTL = 10 * time.Minute

	cacheRetention = 24 * time.Hour

	yybOrigin    = "https://pc.yyb.qq.com"
	yybReferer   = "https://pc.yyb.qq.com/"
	yybUserAgent = "Mozilla/5.0"
)

// OnlineClient calls the YingYongBao dynamicard keyword search endpoint.
type OnlineClient struct {
	Sessions SessionProvider
	HTTP     *http.Client
	Endpoint string
}

// NewOnlineClient constructs an OnlineClient using a direct (no-proxy) HTTP/1.1
// transport matching session/launch.
func NewOnlineClient(sessions SessionProvider) *OnlineClient {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	return &OnlineClient{
		Sessions: sessions,
		HTTP: &http.Client{
			Transport: &http.Transport{
				Proxy:                 nil,
				DialContext:           dialer.DialContext,
				TLSHandshakeTimeout:   5 * time.Second,
				ResponseHeaderTimeout: 20 * time.Second,
				IdleConnTimeout:       30 * time.Second,
				ForceAttemptHTTP2:     false,
			},
			Timeout:       25 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		Endpoint: DefaultSearchEndpoint,
	}
}

// BuildRequest constructs the YingYongBao dynamicard_pcyyb request payload for
// keyword and session.
func BuildRequest(keyword string, session *launch.Session) map[string]any {
	guid, openid, accessToken := extractSearchAuth(session)
	listS := map[string]any{}
	for key, val := range map[string]string{
		"keyword":        keyword,
		"region":         "CN",
		"supplyId":       "2100100018",
		"wx_sdk_version": "5.10.7300.414",
		"architecture":   "x64",
	} {
		listS[key] = map[string]any{"repStr": []string{val}}
	}
	listI := map[string]any{}
	for key, val := range map[string]int{
		"international":               0,
		"client_type":                 0,
		"oem_type":                    0,
		"multi_oaid_switch":           1,
		"wechat_authorization_status": 1,
		"support_wechat_playable_ad":  1,
	} {
		listI[key] = map[string]any{"repInt": []int{val}}
	}
	return map[string]any{
		"head": map[string]any{
			"cmd": "dynamicard_pcyyb",
			"userInfo": map[string]any{
				"guid":    guid,
				"qimei36": "",
			},
			"authInfo": map[string]any{
				"businessId":        "AuthName",
				"qqOpenId":          "",
				"A2":                "",
				"weixinOpenId":      openid,
				"weixinAccessToken": accessToken,
				"authType":          2,
			},
			"hostAppInfo": map[string]any{
				"versionName": "5.7700.6773",
				"scene":       "search_result",
			},
		},
		"body": map[string]any{
			"bid":     "yybpcclient",
			"preview": false,
			"layout":  "",
			"listS":   listS,
			"listI":   listI,
			"offset":  0,
			"size":    3,
			"trace":   false,
		},
	}
}

func extractSearchAuth(session *launch.Session) (guid, openid, accessToken string) {
	if session == nil {
		return "", "", ""
	}
	pairs := parseCookiePairs(session.Cookie)
	guid = strings.TrimSpace(session.GUID)
	if guid == "" {
		guid = pairs["guid"]
	}
	openid = strings.TrimSpace(session.OpenID)
	if openid == "" {
		openid = pairs["openid"]
	}
	// Prefer the ordinary YingYongBao accesstoken from Cookie when present,
	// since launch.Session.AccessToken may hold the separate wxapp PCSDK token.
	accessToken = pairs["accesstoken"]
	if accessToken == "" {
		accessToken = strings.TrimSpace(session.AccessToken)
	}
	return guid, openid, accessToken
}

func cookieForSearch(session *launch.Session) string {
	if session == nil {
		return ""
	}
	if strings.TrimSpace(session.Cookie) != "" {
		return session.Cookie
	}
	guid, openid, accessToken := extractSearchAuth(session)
	return buildCookieHeader(map[string]string{
		"guid":         guid,
		"openid":       openid,
		"accesstoken":  accessToken,
		"refreshtoken": session.RefreshToken,
		"logintype":    session.LoginType,
		"scope":        session.Scope,
	})
}

// Normalize validates a raw dynamicard_pcyyb JSON response and extracts
// mini-program and mini-game items matching the contract result fields.
func Normalize(value map[string]any, keyword string, limit int) (map[string]any, error) {
	res, _, err := normalizeWithAll(value, keyword, limit)
	return res, err
}

func normalizeWithAll(value map[string]any, keyword string, limit int) (map[string]any, []map[string]any, error) {
	fail := func() (map[string]any, []map[string]any, error) {
		return nil, nil, errors.New("search response envelope or card metadata invalid")
	}
	if value == nil {
		return fail()
	}
	ret, ok := value["ret"].(float64)
	if !ok {
		return fail()
	}
	if ret != 0 {
		return nil, nil, fmt.Errorf("search rejected; ret=%v", ret)
	}
	data := asMap(value["data"])
	components, ok := data["components"].([]any)
	if !ok || truthy(data["errors"]) {
		return fail()
	}
	allRows := []map[string]any{}
	seen := map[string]bool{}
	sourceCount, cards := 0, 0
	for _, component := range components {
		card := asMap(component)
		if card["cardId"] != "SearchResult" {
			continue
		}
		cards++
		if truthy(card["errors"]) || truthy(card["sourceErrors"]) {
			return fail()
		}
		items, ok := asMap(card["data"])["itemData"].([]any)
		if !ok {
			return fail()
		}
		sourceCount += len(items)
		for _, raw := range items {
			item := asMap(raw)
			if item == nil {
				return fail()
			}
			appid := strVal(item["pkg_name"])
			kind := intVal(item["game_type"])
			if !ValidAppID(appid) || (kind != 2 && kind != 3) || seen[appid] {
				continue
			}
			seen[appid] = true
			name := strVal(item["name"])
			kindName := "mini_program"
			if kind == 2 {
				kindName = "mini_game"
			}
			nameMatch := strings.Contains(strings.ToLower(name), strings.ToLower(keyword))
			match := "recommended"
			if appid == keyword {
				match = "appid"
			} else if nameMatch {
				match = "name"
			}
			matchNote := map[string]string{
				"name":        "名称包含关键词",
				"appid":       "AppID 精确匹配",
				"recommended": "服务端推荐/其他匹配",
			}[match]
			row := map[string]any{
				"appid":                 appid,
				"name":                  name,
				"game_type":             kind,
				"kind":                  kindName,
				"status":                strVal(item["status"]),
				"online":                strVal(item["status"]) == "1",
				"name_contains_keyword": nameMatch || keyword == appid,
				"match":                 match,
				"match_note":            matchNote,
			}
			if icon := strings.TrimSpace(strVal(item["icon"])); icon != "" {
				row["icon"] = icon
			}
			if desc := firstNonEmpty(item, "editor_intro", "description", "brief"); desc != "" {
				row["desc"] = desc
			}
			allRows = append(allRows, row)
		}
	}
	offset, size, total := intVal(data["offset"]), intVal(data["size"]), intVal(data["total"])
	if cards == 0 || offset < 0 || total < 0 || size <= 0 {
		return fail()
	}
	available := len(allRows)
	sliced := allRows[:min(len(allRows), limit)]
	matches := 0
	for _, row := range sliced {
		if row["name_contains_keyword"] == true {
			matches++
		}
	}
	var next any
	if offset+size < total {
		next = offset + size
	}
	result := map[string]any{
		"keyword":                 keyword,
		"source":                  "yyb",
		"grade":                   "confirmed",
		"hits":                    len(sliced),
		"items":                   sliced,
		"available_mini_programs": available,
		"server_search_items":     sourceCount,
		"truncated":               available > limit,
		"name_match_count":        matches,
		"pagination": map[string]any{
			"unit":             "cards",
			"offset":           offset,
			"size":             size,
			"total":            total,
			"next_card_offset": next,
		},
		"catalog_exhaustive": false,
		"note":               "服务端搜索卡片可能含相关或推广结果；limit 仅裁剪本次结果，未验证应用级翻页。",
	}
	return result, allRows, nil
}

// Search queries YingYongBao's dynamicard_pcyyb endpoint for keyword.
func (o *OnlineClient) Search(ctx context.Context, keyword string, limit int) (map[string]any, error) {
	result, _, err := o.searchWithAll(ctx, keyword, limit)
	return result, err
}

func (o *OnlineClient) searchWithAll(ctx context.Context, keyword string, limit int) (map[string]any, []map[string]any, error) {
	keyword, err := validateSearchInput(keyword, limit)
	if err != nil {
		return nil, nil, err
	}
	if o == nil || o.Sessions == nil {
		return nil, nil, errors.New("online search requires a logged-in session provider")
	}
	session, err := o.Sessions.Session(ctx)
	if err != nil {
		return nil, nil, err
	}
	if session == nil {
		return nil, nil, errors.New("session provider returned nil session")
	}
	guid, openid, accessToken := extractSearchAuth(session)
	if guid == "" || openid == "" || accessToken == "" {
		return nil, nil, errors.New("session credentials incomplete (missing guid, openid, or accesstoken)")
	}

	var body bytes.Buffer
	enc := json.NewEncoder(&body)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(BuildRequest(keyword, session)); err != nil {
		return nil, nil, errors.New("failed to encode search request")
	}

	endpoint := o.Endpoint
	if endpoint == "" {
		endpoint = DefaultSearchEndpoint
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &body)
	if err != nil {
		return nil, nil, errors.New("search request construction failed")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Cookie", cookieForSearch(session))
	req.Header.Set("User-Agent", yybUserAgent)
	req.Header.Set("Origin", yybOrigin)
	req.Header.Set("Referer", yybReferer)

	client := o.HTTP
	if client == nil {
		client = NewOnlineClient(nil).HTTP
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, errors.New("search transport failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("search HTTP status=%d", resp.StatusCode)
	}
	var value map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&value); err != nil {
		return nil, nil, errors.New("search returned invalid JSON")
	}
	result, allRows, err := normalizeWithAll(value, keyword, limit)
	if err != nil {
		return nil, nil, err
	}
	result["auth_source"] = map[string]any{"provider": "desktop_login", "account_selected": true}
	return result, allRows, nil
}

func validateSearchInput(keyword string, limit int) (string, error) {
	trimmed := strings.TrimSpace(keyword)
	if trimmed == "" || len([]rune(trimmed)) > 200 || strings.IndexFunc(trimmed, unicode.IsControl) >= 0 || limit < 1 || limit > 100 {
		return "", errors.New("keyword requires 1..200 characters without control characters; limit 1..100")
	}
	return trimmed, nil
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	case float64:
		return x != 0
	default:
		return true
	}
}

// searchCache stores recent online search results in memory and optionally at
// <WorkDir>/catalog/search_cache.json with a 10-minute reuse TTL and 24-hour
// disk retention.
type searchCache struct {
	path string
	ttl  time.Duration
	now  func() time.Time

	mu      sync.Mutex
	loaded  bool
	entries map[string]cachedSearch
}

type cachedSearch struct {
	Key        string           `json:"key"`
	Source     string           `json:"source"`
	Keyword    string           `json:"keyword"`
	Items      []map[string]any `json:"items"`
	Exhaustive bool             `json:"exhaustive"`
	Extra      map[string]any   `json:"extra,omitempty"`
	CreatedMS  int64            `json:"created_ms"`
}

func newSearchCache(workDir string, ttl time.Duration) *searchCache {
	if ttl <= 0 {
		ttl = DefaultCacheTTL
	}
	p := ""
	if strings.TrimSpace(workDir) != "" {
		p = filepath.Join(workDir, "catalog", "search_cache.json")
	}
	return &searchCache{
		path:    p,
		ttl:     ttl,
		now:     time.Now,
		entries: map[string]cachedSearch{},
	}
}

func (c *searchCache) loadLocked() {
	if c.loaded {
		return
	}
	c.loaded = true
	if c.path == "" {
		return
	}
	raw, err := os.ReadFile(c.path)
	if err != nil {
		return
	}
	var disk map[string]cachedSearch
	if json.Unmarshal(raw, &disk) == nil && disk != nil {
		c.entries = disk
	}
}

func (c *searchCache) saveLocked() {
	if c.path == "" {
		return
	}
	cutoff := c.now().Add(-cacheRetention).UnixMilli()
	for k, e := range c.entries {
		if e.CreatedMS < cutoff {
			delete(c.entries, k)
		}
	}
	encoded, err := json.MarshalIndent(c.entries, "", "  ")
	if err != nil {
		return
	}
	_ = writeFileAtomic(c.path, append(encoded, '\n'))
}

func cacheKey(account, source, keyword string) string {
	return account + "|" + source + "|" + keyword
}

func (c *searchCache) get(account, source, keyword string, limit int) (map[string]any, bool) {
	if c == nil || account == "" {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loadLocked()

	key := cacheKey(account, source, keyword)
	entry, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	age := c.now().Sub(time.UnixMilli(entry.CreatedMS))
	if age < 0 || age > c.ttl {
		return nil, false
	}
	if len(entry.Items) < limit && !entry.Exhaustive {
		return nil, false
	}
	n := min(len(entry.Items), limit)
	sliced := make([]map[string]any, n)
	matches := 0
	for i := range n {
		row := make(map[string]any, len(entry.Items[i]))
		for k, v := range entry.Items[i] {
			row[k] = v
		}
		if row["name_contains_keyword"] == true {
			matches++
		}
		sliced[i] = row
	}
	out := map[string]any{
		"keyword":            keyword,
		"source":             source,
		"grade":              "confirmed",
		"hits":               len(sliced),
		"count":              len(sliced),
		"name_match_count":   matches,
		"items":              sliced,
		"truncated":          len(entry.Items) > limit,
		"cached":             true,
		"cached_age_seconds": int(age.Seconds()),
		"note_cached":        "本地缓存命中，未重复请求服务端；超过缓存时间后会自动重新获取",
	}
	for k, v := range entry.Extra {
		if _, exists := out[k]; !exists && v != nil {
			out[k] = v
		}
	}
	if source == "wechat" && intVal(out["total"]) > n {
		out["truncated"] = true
	}
	return out, true
}

func (c *searchCache) put(account, source, keyword string, items []map[string]any, exhaustive bool, extra map[string]any) {
	if c == nil || account == "" || len(items) == 0 && source != "wechat" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loadLocked()

	copied := make([]map[string]any, len(items))
	for i, it := range items {
		row := make(map[string]any, len(it))
		for k, v := range it {
			row[k] = v
		}
		copied[i] = row
	}
	key := cacheKey(account, source, keyword)
	c.entries[key] = cachedSearch{
		Key:        key,
		Source:     source,
		Keyword:    keyword,
		Items:      copied,
		Exhaustive: exhaustive,
		Extra:      extra,
		CreatedMS:  c.now().UnixMilli(),
	}
	c.saveLocked()
}
