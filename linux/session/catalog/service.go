package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"wmpf-lab/session/launch"
	"wmpf-lab/session/toolkit"
)

const (
	searchMiniProgramsDesc   = "按名称或关键词检索。默认综合本机、补充目录和应用宝，缺少全名命中时再查已配置的微信搜索。结果按来源标记，精确命中优先。"
	searchMiniProgramsSchema = `{"properties":{"keyword":{"title":"关键词","type":"string"},"limit":{"type":"integer","title":"数量","default":30,"minimum":1,"maximum":100},"source":{"type":"string","title":"来源","default":"auto","enum":["auto","yyb","offline","wechat","online","local"],"description":"auto 综合搜索，yyb 或 online 仅应用宝，offline 或 local 仅本机索引。wechat 需要单独配置搜索服务。"},"include_unlisted":{"type":"boolean","default":false,"title":"应用宝搜索同时查未收录名称"}},"required":["keyword"],"title":"参数","type":"object"}`

	getAppDetailDesc   = "查询小程序的本机索引、包版本和应用宝上架状态。未启动时请提供 appid。未收录可按原 AppID 申请启动，direct 不保证宿主允许打开。"
	getAppDetailSchema = `{"properties":{"appid":{"title":"AppID","type":"string","description":"目标 AppID"},"session_id":{"title":"会话 ID","type":"string","description":"可选：指定多小程序并发调试下的目标会话 ID；省略时使用当前活动会话"}},"title":"参数","type":"object"}`

	indexDesc   = "管理本机索引：统计、浏览、重建或列出已索引应用的包。在线搜索使用 search_mini_programs。"
	indexSchema = `{"properties":{"action":{"default":"stats","enum":["stats","browse","rebuild","packages"],"title":"动作","type":"string","description":"操作类型"},"limit":{"default":50,"title":"数量","type":"integer","description":"返回数量上限"},"offset":{"default":0,"title":"偏移","type":"integer","description":"读取偏移"},"session_id":{"type":"string","description":"运行会话 ID","title":"会话 ID"},"appid":{"type":"string","description":"目标 AppID","title":"AppID"}},"title":"参数","type":"object"}`
)

const wechatMaxLimit = 50

// Service implements the three contract catalog tools: search_mini_programs,
// get_app_detail, and index.
type Service struct {
	Local          *Local
	Online         *OnlineClient
	Launch         *launch.Client
	Sessions       SessionProvider
	AppletSearcher AppletSearcher
	ActiveAppID    func(ctx context.Context, sessionID string) string
	UnpackedDir    func(appID string) string
	WorkDir        string

	searchScope  func(context.Context) string
	cache        *searchCache
	listingMu    sync.Mutex
	listingCache map[string]cachedListing
	listingTTL   time.Duration
}

type cachedListing struct {
	listing launch.Listing
	at      time.Time
}

// NewService constructs a Service from deps.
func NewService(deps Deps) *Service {
	ttl := deps.CacheTTL
	if ttl <= 0 {
		ttl = DefaultCacheTTL
	}
	online := deps.OnlineClient
	if online == nil {
		online = NewOnlineClient(deps.Session)
	}
	launchClient := deps.LaunchClient
	if launchClient == nil {
		launchClient = launch.New()
	}
	return &Service{
		Local:          NewLocal(deps.Roots, deps.WorkDir),
		Online:         online,
		Launch:         launchClient,
		Sessions:       deps.Session,
		AppletSearcher: deps.AppletSearcher,
		ActiveAppID:    deps.ActiveAppID,
		UnpackedDir:    deps.UnpackedDir,
		WorkDir:        deps.WorkDir,
		searchScope:    deps.SearchScope,
		cache:          newSearchCache(deps.WorkDir, ttl),
		listingCache:   map[string]cachedListing{},
		listingTTL:     ttl,
	}
}

// Register adds search_mini_programs, get_app_detail, and index to add.
func Register(add toolkit.Adder, deps Deps) {
	for _, t := range Tools(deps) {
		add.Add(t)
	}
}

// Tools returns the toolkit.Tool definitions for the three catalog tools.
func Tools(deps Deps) []toolkit.Tool {
	return NewService(deps).Tools()
}

// Tools returns the toolkit.Tool definitions bound to s.
func (s *Service) Tools() []toolkit.Tool {
	return []toolkit.Tool{
		{
			Name:        "search_mini_programs",
			Description: searchMiniProgramsDesc,
			Schema:      searchMiniProgramsSchema,
			Call:        s.handleSearchMiniPrograms,
		},
		{
			Name:        "get_app_detail",
			Description: getAppDetailDesc,
			Schema:      getAppDetailSchema,
			Call:        s.handleGetAppDetail,
		},
		{
			Name:        "index",
			Description: indexDesc,
			Schema:      indexSchema,
			Call:        s.handleIndex,
		},
	}
}

// SearchParams holds decoded arguments for search_mini_programs.
type SearchParams struct {
	Keyword         string `json:"keyword"`
	Limit           *int   `json:"limit"`
	Source          string `json:"source"`
	IncludeUnlisted bool   `json:"include_unlisted"`
}

// DetailParams holds decoded arguments for get_app_detail.
type DetailParams struct {
	AppID     string `json:"appid"`
	SessionID string `json:"session_id"`
}

// IndexParams holds decoded arguments for index.
type IndexParams struct {
	Action    string `json:"action"`
	Limit     *int   `json:"limit"`
	Offset    *int   `json:"offset"`
	SessionID string `json:"session_id"`
	AppID     string `json:"appid"`
}

func (s *Service) handleSearchMiniPrograms(ctx context.Context, raw json.RawMessage) (any, error) {
	var args SearchParams
	if err := decodeArguments(raw, &args); err != nil {
		return nil, err
	}
	return s.SearchMiniPrograms(ctx, args)
}

func (s *Service) handleGetAppDetail(ctx context.Context, raw json.RawMessage) (any, error) {
	var args DetailParams
	if err := decodeArguments(raw, &args); err != nil {
		return nil, err
	}
	return s.GetAppDetail(ctx, args)
}

func (s *Service) handleIndex(ctx context.Context, raw json.RawMessage) (any, error) {
	var args IndexParams
	if err := decodeArguments(raw, &args); err != nil {
		return nil, err
	}
	return s.Index(ctx, args)
}

// ResolveLaunchName checks all exact names before any display limit can hide ambiguity.
func (s *Service) ResolveLaunchName(ctx context.Context, name string) (string, error) {
	name = strings.TrimSpace(name)
	id, err := s.Local.ResolveLaunchName(ctx, name)
	if !errors.Is(err, errLocalNameMissing) {
		return id, err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	dir, err := s.directory()
	if err != nil {
		return "", err
	}
	for _, e := range dir {
		if e.Name == name {
			if id != "" && id != e.AppID {
				return "", errors.New("补充目录中有多个同名小程序，请指定 AppID")
			}
			id = e.AppID
		}
	}
	_, rows, onlineErr := s.Online.searchWithAll(ctx, name, 100)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	for _, row := range rows {
		if row["kind"] != "mini_program" || row["online"] != true || row["match"] != "name" || strings.TrimSpace(strVal(row["name"])) != name {
			continue
		}
		candidate := strVal(row["appid"])
		if id != "" && id != candidate {
			return "", errors.New("搜索结果中有多个同名小程序，请指定 AppID")
		}
		id = candidate
	}
	if id != "" {
		return id, nil
	}
	if s.wechatAvailable() {
		limit := wechatMaxLimit
		out, err := s.SearchMiniPrograms(ctx, SearchParams{Keyword: name, Source: "wechat", Limit: &limit})
		if err != nil {
			return "", err
		}
		if out["grade"] != "confirmed" || out["truncated"] == true {
			return "", errors.New("微信搜索失败或结果不完整，无法确认唯一名称")
		}
		for _, row := range out["items"].([]map[string]any) {
			if row["kind"] == "mini_program" && row["name"] == name && ValidAppID(strVal(row["appid"])) {
				if id != "" && id != row["appid"] {
					return "", errors.New("微信返回多个同名小程序，请指定 AppID")
				}
				id = strVal(row["appid"])
			}
		}
		if id != "" {
			return id, nil
		}
	}
	if onlineErr != nil {
		return "", errors.New("未找到同名小程序且应用宝查询失败，请检查登录状态和网络")
	}
	if s.AppletSearcher == nil {
		return "", errors.New("未找到同名小程序，微信搜索未配置，请核对全名或补充 catalog/names.json")
	}
	return "", errors.New("未找到同名可用小程序，请核对全名或指定 AppID")
}

// SearchCapabilities reports which search backends are usable right now,
// matching the Windows workbench: 微信 only appears when wx-search and
// account.json are both present; 应用宝 and 离线 are always available.
func (s *Service) SearchCapabilities() map[string]any {
	wechat := s.wechatAvailable()
	sources := make([]map[string]any, 0, 3)
	if wechat {
		sources = append(sources, map[string]any{"value": "wechat", "label": "微信", "available": true})
	}
	sources = append(sources,
		map[string]any{"value": "yyb", "label": "应用宝", "available": true},
		map[string]any{"value": "offline", "label": "离线", "available": true},
	)
	return map[string]any{"wechat": wechat, "sources": sources}
}

// wechatAvailable reports whether source=wechat can run right now. Providers
// that do not implement AvailableAppletSearcher are assumed available.
func (s *Service) wechatAvailable() bool {
	if s.AppletSearcher == nil {
		return false
	}
	if a, ok := s.AppletSearcher.(AvailableAppletSearcher); ok {
		return a.Available()
	}
	return true
}

func (s *Service) wechatExplicitlyUnavailable() bool {
	if s.AppletSearcher == nil {
		return true
	}
	if a, ok := s.AppletSearcher.(AvailableAppletSearcher); ok {
		return !a.Available()
	}
	return false
}

func (s *Service) wechatUnavailableMessage() string {
	if s.AppletSearcher == nil {
		return "当前服务没有微信搜索通道。应用宝搜索请指定 yyb，本机检索请指定 offline。"
	}
	if a, ok := s.AppletSearcher.(AvailableAppletSearcher); ok {
		if reason := strings.TrimSpace(a.UnavailableReason()); reason != "" {
			return reason
		}
	}
	return "微信搜索当前不可用"
}

func (s *Service) searchWechat(ctx context.Context, keyword string, limit int) (*WechatSearchResult, error) {
	if scoped, ok := s.AppletSearcher.(ScopedAppletSearcher); ok {
		appid := ""
		if s.ActiveAppID != nil {
			appid = strings.TrimSpace(s.ActiveAppID(ctx, ""))
		}
		return scoped.SearchAppletsScoped(ctx, keyword, limit, appid)
	}
	return s.AppletSearcher.SearchApplets(ctx, keyword)
}

func (s *Service) accountCacheKey(ctx context.Context) string {
	if s.searchScope == nil {
		return ""
	}
	return s.searchScope(ctx)
}

func (s *Service) cacheSearch(ctx context.Context, scope, source, keyword string, rows []map[string]any, extra map[string]any) {
	if scope != "" && s.accountCacheKey(ctx) == scope {
		s.cache.put(scope, source, keyword, rows, true, extra)
	}
}

// SearchMiniPrograms respects explicit single-source searches.
func (s *Service) SearchMiniPrograms(ctx context.Context, args SearchParams) (map[string]any, error) {
	limit := 30
	if args.Limit != nil {
		limit = *args.Limit
	}
	keyword, err := validateSearchInput(args.Keyword, limit)
	if err != nil {
		return nil, err
	}
	source := strings.ToLower(strings.TrimSpace(args.Source))
	if source == "" || source == "auto" || args.IncludeUnlisted && (source == "yyb" || source == "online") {
		return s.combinedSearch(ctx, keyword, limit)
	}
	switch source {
	case "online":
		source = "yyb"
	case "local":
		source = "offline"
	case "yyb", "wechat", "offline":
	default:
		return nil, fmt.Errorf("unsupported search source %q (expected auto, yyb, online, wechat, offline, or local)", args.Source)
	}

	switch source {
	case "offline":
		items, err := s.Local.Search(ctx, keyword, limit)
		if err != nil {
			return nil, err
		}
		grade := "candidate"
		if len(items) > 0 {
			grade = "confirmed"
		}
		return map[string]any{
			"keyword": keyword,
			"source":  "offline",
			"grade":   grade,
			"hits":    len(items),
			"items":   items,
			"note":    "只覆盖本机索引。在线搜索请把 source 设为 yyb。",
		}, nil

	case "wechat":
		effLimit := min(limit, wechatMaxLimit)
		if !s.wechatAvailable() {
			return map[string]any{
				"keyword": keyword,
				"source":  "wechat",
				"grade":   "unavailable",
				"error":   s.wechatUnavailableMessage(),
			}, nil
		}
		cacheAccount := s.accountCacheKey(ctx)
		if hit, ok := s.cache.get(cacheAccount, "wechat", keyword, effLimit); ok && s.accountCacheKey(ctx) == cacheAccount {
			return hit, nil
		}
		res, err := s.searchWechat(ctx, keyword, effLimit)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			out := map[string]any{
				"keyword": keyword,
				"source":  "wechat",
				"grade":   "blocked",
				"error":   err.Error(),
			}
			if res != nil {
				if res.Stage != "" {
					out["stage"] = res.Stage
				}
				if res.Code != nil {
					out["code"] = res.Code
				}
				if res.Session != "" {
					out["session"] = res.Session
				}
				if res.CacheSeconds != nil {
					out["cache_seconds"] = res.CacheSeconds
				}
			}
			return out, nil
		}
		allRows := normalizeWechatApplets(res, keyword)
		sliced := allRows[:min(len(allRows), effLimit)]
		total := len(allRows)
		searchID := ""
		if res != nil {
			if res.Total > total {
				total = res.Total
			}
			searchID = res.SearchID
		}
		note := "微信客户端同源接口（pcmsgchannel）返回的候选项，不代表应用宝已收录或允许启动；服务端有风控，请勿连续或批量调用。"
		s.cacheSearch(ctx, cacheAccount, "wechat", keyword, allRows, map[string]any{
			"note":      note,
			"search_id": searchID,
			"total":     total,
		})
		return map[string]any{
			"keyword":   keyword,
			"source":    "wechat",
			"grade":     "confirmed",
			"hits":      len(sliced),
			"count":     len(sliced),
			"total":     total,
			"search_id": searchID,
			"truncated": total > len(sliced),
			"items":     sliced,
			"note":      note,
		}, nil

	default: // yyb
		cacheAccount := s.accountCacheKey(ctx)
		if hit, ok := s.cache.get(cacheAccount, "yyb", keyword, limit); ok && s.accountCacheKey(ctx) == cacheAccount {
			return hit, nil
		}
		out, allRows, err := s.Online.searchWithAll(ctx, keyword, limit)
		if err != nil {
			return map[string]any{
				"keyword": keyword,
				"source":  "yyb",
				"grade":   "blocked",
				"error":   err.Error(),
			}, nil
		}
		out["source"] = "yyb"
		s.cacheSearch(ctx, cacheAccount, "yyb", keyword, allRows, map[string]any{
			"note":                    out["note"],
			"available_mini_programs": out["available_mini_programs"],
			"server_search_items":     out["server_search_items"],
			"pagination":              out["pagination"],
			"catalog_exhaustive":      out["catalog_exhaustive"],
			"auth_source":             out["auth_source"],
		})
		return out, nil
	}
}

func normalizeWechatApplets(res *WechatSearchResult, keyword string) []map[string]any {
	if res == nil {
		return []map[string]any{}
	}
	out := make([]map[string]any, 0, len(res.Applets))
	seen := map[string]bool{}
	kwLower := strings.ToLower(keyword)
	for _, a := range res.Applets {
		a.Name = strings.TrimSpace(a.Name)
		if !ValidAppID(a.AppID) || a.Name == "" || seen[a.AppID] {
			continue
		}
		seen[a.AppID] = true
		kind := a.Kind
		if kind == "" {
			kind = "mini_program"
		}
		nameMatch := strings.Contains(strings.ToLower(a.Name), kwLower)
		match := "recommended"
		if a.AppID == keyword {
			match = "appid"
		} else if nameMatch {
			match = "name"
		}
		row := map[string]any{
			"appid":                 a.AppID,
			"name":                  a.Name,
			"username":              a.Username,
			"desc":                  a.Desc,
			"icon":                  a.Icon,
			"refer":                 a.Refer,
			"kind":                  kind,
			"name_contains_keyword": nameMatch || a.AppID == keyword,
			"match":                 match,
			"match_note":            "微信搜索结果",
		}
		out = append(out, row)
	}
	return out
}

// GetAppDetail implements get_app_detail: YingYongBao listing lookup plus local
// packages, versions, counts, plaintext materials, base libraries, and source
// readiness.
func (s *Service) GetAppDetail(ctx context.Context, args DetailParams) (map[string]any, error) {
	id := strings.TrimSpace(args.AppID)
	if id == "" && s.ActiveAppID != nil {
		id = strings.TrimSpace(s.ActiveAppID(ctx, strings.TrimSpace(args.SessionID)))
	}
	if id == "" {
		return nil, errors.New("appid 为空且当前没有活动会话")
	}
	if !ValidAppID(id) {
		return nil, errors.New("appid 必须是 wx+16位小写十六进制")
	}

	listing, liveOK, liveErr := s.lookupListing(ctx, id)
	if liveOK {
		_ = s.Local.RecordListing(ctx, listing)
	}

	indexed, err := s.Local.Get(ctx, id)
	if err != nil {
		indexed = nil
	}
	pkgs, err := s.Local.ListPackages(ctx, id)
	if err != nil {
		return nil, err
	}
	materials, err := s.Local.CollectPlaintext(ctx, id)
	if err != nil {
		return nil, err
	}

	// If online lookup failed or was not configured, fall back to cached
	// listing metadata on the local index when available.
	if !liveOK && indexed != nil && indexed.ListingState != "" {
		listing.State = indexed.ListingState
		if indexed.Listed != nil {
			listing.Listed = *indexed.Listed
		}
		if indexed.GameType > 0 {
			listing.GameType = indexed.GameType
		}
		if listing.Reason == "" {
			listing.Reason = indexed.ListingReason
		} else if indexed.ListingReason != "" {
			listing.Reason = indexed.ListingReason + " (cached; live check: " + liveErr + ")"
		}
	}

	name := strings.TrimSpace(listing.AppName)
	if name == "" && indexed != nil && indexed.Name != nil {
		name = *indexed.Name
	}
	if name == "" {
		dir, err := s.directory()
		if err != nil {
			return nil, err
		}
		for _, e := range dir {
			if e.AppID == id {
				name = e.Name
				break
			}
		}
	}

	var totalBytes int64
	allEnc := len(pkgs) > 0
	versions := []string{}
	mainN, subN, pluginN := 0, 0, 0
	l1Files := make([]string, 0, len(pkgs))
	for _, p := range pkgs {
		totalBytes += p.Bytes
		allEnc = allEnc && p.Encrypted
		versions = appendUniqueSorted(versions, p.Version)
		l1Files = append(l1Files, p.File)
		switch p.Kind {
		case "main":
			mainN++
		case "subpackage":
			subN++
		case "plugin":
			pluginN++
		}
	}

	libs := []string{}
	for _, l := range materials.BaseLibrary {
		libs = appendUniqueSorted(libs, l.RealName)
	}
	for _, pl := range materials.PublicLibs {
		libs = appendUniqueSorted(libs, "publicLib/"+pl.Version+"/"+pl.File)
	}

	packageSource := "local_index"
	if len(pkgs) > 0 {
		packageSource = pkgs[0].Source
	}

	kind := ""
	switch listing.GameType {
	case 2:
		kind = "mini_game"
	case 3:
		kind = "mini_program"
	}

	launchHint := "unknown"
	if liveOK {
		if listing.Listed {
			launchHint = "direct"
		} else {
			launchHint = "two_hop"
		}
	}

	unpacked := s.findUnpackedDir(id)
	readiness := map[string]any{
		"l0_memory_ready":     false,
		"l0_loaded_scripts":   0,
		"l1_runtime_packages": l1Files,
		"l2_full_export": map[string]any{
			"available":    unpacked != "",
			"unpacked_dir": unpacked,
		},
	}

	return map[string]any{
		"appid":                  id,
		"display_appid":          id,
		"name":                   name,
		"game_type":              listing.GameType,
		"kind":                   kind,
		"status":                 listing.Status,
		"listing_state":          listing.State,
		"listing_reason":         listing.Reason,
		"listed":                 listing.Listed,
		"launch_mode_hint":       launchHint,
		"versions":               versions,
		"package_count":          len(pkgs),
		"main_count":             mainN,
		"subpackage_count":       subN,
		"plugin_count":           pluginN,
		"package_source":         packageSource,
		"indexed":                indexed,
		"packages":               pkgs,
		"package_bytes":          totalBytes,
		"packages_all_encrypted": allEnc,
		"plaintext_file_count":   materials.PlaintextFiles,
		"base_library":           libs,
		"public_libs":            materials.PublicLibs,
		"source_readiness":       readiness,
	}, nil
}

func (s *Service) lookupListing(ctx context.Context, appID string) (launch.Listing, bool, string) {
	s.listingMu.Lock()
	if cached, ok := s.listingCache[appID]; ok && time.Since(cached.at) <= s.listingTTL {
		s.listingMu.Unlock()
		return cached.listing, true, ""
	}
	s.listingMu.Unlock()

	if s.Sessions == nil || s.Launch == nil {
		return launch.Listing{
			AppID:  appID,
			State:  "unknown",
			Reason: "no online session provider configured",
		}, false, "no online session provider configured"
	}
	sess, err := s.Sessions.Session(ctx)
	if err != nil {
		return launch.Listing{
			AppID:  appID,
			State:  "unknown",
			Reason: err.Error(),
		}, false, err.Error()
	}
	if sess == nil {
		return launch.Listing{
			AppID:  appID,
			State:  "unknown",
			Reason: "session provider returned nil session",
		}, false, "session provider returned nil session"
	}
	listing, err := s.Launch.ClassifyApp(ctx, *sess, appID)
	if err != nil {
		return launch.Listing{
			AppID:  appID,
			State:  "unknown",
			Reason: err.Error(),
		}, false, err.Error()
	}
	s.listingMu.Lock()
	s.listingCache[appID] = cachedListing{listing: listing, at: time.Now()}
	s.listingMu.Unlock()
	return listing, true, ""
}

func (s *Service) findUnpackedDir(appID string) string {
	if s.UnpackedDir != nil {
		return s.UnpackedDir(appID)
	}
	if strings.TrimSpace(s.WorkDir) == "" {
		return ""
	}
	bases := []string{
		filepath.Join(s.WorkDir, "wxapkg", appID),
		filepath.Join(s.WorkDir, "wxapkg-export", appID),
	}
	var bestDir string
	var bestMod time.Time
	consider := func(dir string) {
		for _, name := range []string{"app-config.json", "app.json"} {
			info, err := os.Stat(filepath.Join(dir, name))
			if err == nil && !info.IsDir() {
				if st, err := os.Stat(dir); err == nil && (bestDir == "" || st.ModTime().After(bestMod)) {
					bestDir, bestMod = dir, st.ModTime()
				}
				return
			}
		}
	}
	for _, base := range bases {
		var walk func(dir string, depth int)
		walk = func(dir string, depth int) {
			if depth > 4 {
				return
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				return
			}
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				child := filepath.Join(dir, e.Name())
				consider(child)
				walk(child, depth+1)
			}
		}
		walk(base, 0)
	}
	return bestDir
}

// Index executes the contract index tool actions: stats, rebuild, browse, and
// packages.
func (s *Service) Index(ctx context.Context, args IndexParams) (map[string]any, error) {
	action := strings.ToLower(strings.TrimSpace(args.Action))
	if action == "" {
		action = "stats"
	}
	switch action {
	case "stats":
		return s.Local.Stats(ctx)
	case "rebuild":
		idx, err := s.Local.Rebuild(ctx)
		if err != nil {
			return nil, err
		}
		stats := statsFromIndex(idx, s.Local.IndexPath())
		stats["app_count"] = idx.AppCount
		return stats, nil
	case "browse":
		limit := 50
		if args.Limit != nil {
			limit = *args.Limit
		}
		offset := 0
		if args.Offset != nil {
			offset = *args.Offset
		}
		return s.Local.Browse(ctx, offset, limit, args.AppID)
	case "packages":
		return s.Local.Packages(ctx, args.AppID)
	default:
		return nil, fmt.Errorf("unknown index action %q (expected stats, browse, rebuild, or packages)", args.Action)
	}
}

func decodeArguments(raw json.RawMessage, into any) error {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		raw = json.RawMessage("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return fmt.Errorf("arguments: %w", err)
	}
	// Ensure there is no trailing garbage after the first JSON object.
	var extra any
	if err := dec.Decode(&extra); err == nil {
		return errors.New("arguments: unexpected trailing data")
	}
	return nil
}
