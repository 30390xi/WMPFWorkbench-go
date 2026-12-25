package catalog

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Only the operator can populate this directory. Rebuilding the runtime index
// neither removes these names nor treats them as installed applications.
type directoryEntry struct {
	Name  string `json:"name"`
	AppID string `json:"appid"`
}

func (s *Service) directory() ([]directoryEntry, error) {
	if s.WorkDir == "" {
		return nil, nil
	}
	f, err := os.Open(filepath.Join(s.WorkDir, "catalog", "names.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	const maxSize = 16 << 20
	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil {
		return nil, err
	}
	var entries []directoryEntry
	if len(data) > maxSize || json.Unmarshal(data, &entries) != nil || entries == nil {
		return nil, errors.New("catalog/names.json 需要不超过 16 MiB 的名称和 AppID 数组")
	}
	for i := range entries {
		e := &entries[i]
		e.Name, err = validateSearchInput(e.Name, 1)
		if err != nil || !ValidAppID(e.AppID) {
			return nil, fmt.Errorf("catalog/names.json 第 %d 项名称或 AppID 无效", i+1)
		}
	}
	return entries, nil
}

// DataXSearcher sends only the keyword to the configured third-party search service.
func DataXSearcher(key string) AppletSearcher {
	return dataXSearch("https://api.dataxapi.com/v1/wechat/miniprograms/search", key)
}

// A paid provider is used only after explicit configuration by the operator.
// Never forward runtime cookies or attach the key to a redirect.
func dataXSearch(endpoint, key string) AppletSearcher {
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return AppletSearcherFunc(func(ctx context.Context, keyword string) (*WechatSearchResult, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?query="+url.QueryEscape(keyword), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("X-Max-Price", "0.10")
		res, err := client.Do(req)
		if err != nil {
			return nil, errors.New("微信搜索服务连接失败")
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("微信搜索服务返回 HTTP %d", res.StatusCode)
		}
		var body struct {
			Code string `json:"code"`
			Data struct {
				Items []struct {
					AppID  string `json:"app_id"`
					Name   string `json:"name"`
					IsGame *bool  `json:"is_game"`
				} `json:"items"`
			} `json:"data"`
		}
		if json.NewDecoder(io.LimitReader(res.Body, 2<<20)).Decode(&body) != nil || body.Code != "ok" || body.Data.Items == nil {
			return nil, errors.New("微信搜索响应异常")
		}
		out := &WechatSearchResult{Keyword: keyword}
		for _, item := range body.Data.Items {
			kind := "unknown"
			if item.IsGame != nil {
				kind = "mini_program"
				if *item.IsGame {
					kind = "mini_game"
				}
			}
			out.Applets = append(out.Applets, WechatApplet{AppID: item.AppID, Name: item.Name, Kind: kind})
		}
		return out, nil
	})
}

func (s *Service) combinedSearch(ctx context.Context, keyword string, limit int) (map[string]any, error) {
	local, err := s.Local.Load(ctx)
	if err != nil {
		return nil, err
	}
	dir, err := s.directory()
	if err != nil {
		return nil, err
	}
	rows := make([]map[string]any, 0)
	seen := make(map[string]bool)
	lower := strings.ToLower(keyword)
	hasExact := false
	add := func(row map[string]any, source string) {
		id := strVal(row["appid"])
		if seen[id] || !ValidAppID(id) {
			return
		}
		seen[id] = true
		row["source"] = source
		if id == keyword || row["name"] == keyword && row["kind"] == "mini_program" && row["online"] != false {
			hasExact = true
		}
		rows = append(rows, row)
	}
	addName := func(name, id, source, kind string) {
		match := "name"
		if id == keyword {
			match = "appid"
		} else if !strings.Contains(strings.ToLower(name), lower) {
			return
		}
		add(map[string]any{"name": name, "appid": id, "kind": kind, "match": match}, source)
	}
	for _, a := range local.Apps {
		if a.Name != nil && launchNameSource(a.NameSource) {
			kind := "mini_program"
			if a.GameType == 2 {
				kind = "mini_game"
			}
			addName(*a.Name, a.AppID, "offline", kind)
		}
	}
	for _, e := range dir {
		addName(e.Name, e.AppID, "directory", "mini_program")
	}
	var warnings []string
	query := func(source string) error {
		n := 100
		res, err := s.SearchMiniPrograms(ctx, SearchParams{Keyword: keyword, Source: source, Limit: &n})
		if err != nil {
			return err
		}
		if res["grade"] != "confirmed" {
			label := "应用宝"
			if source == "wechat" {
				label = "微信搜索"
			}
			warnings = append(warnings, label+"查询不可用")
			return nil
		}
		for _, row := range res["items"].([]map[string]any) {
			add(row, source)
		}
		return ctx.Err()
	}
	wechatFirst := s.wechatAvailable()
	if wechatFirst {
		if err := query("wechat"); err != nil {
			return nil, err
		}
		if !hasExact {
			if err := query("yyb"); err != nil {
				return nil, err
			}
		}
	} else {
		if err := query("yyb"); err != nil {
			return nil, err
		}
		if !hasExact && s.AppletSearcher != nil && !s.wechatExplicitlyUnavailable() {
			if err := query("wechat"); err != nil {
				return nil, err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rank := func(row map[string]any) int {
		if row["name"] == keyword || row["appid"] == keyword {
			return 0
		}
		if row["match"] == "name" {
			return 1
		}
		return 2
	}
	slices.SortStableFunc(rows, func(a, b map[string]any) int { return cmp.Compare(rank(a), rank(b)) })
	n := min(limit, len(rows))
	out := map[string]any{"source": "auto", "keyword": keyword, "items": rows[:n], "hits": n, "total": len(rows), "truncated": n < len(rows), "grade": "confirmed"}
	if !hasExact && !s.wechatAvailable() {
		warnings = append(warnings, "未配置微信在线搜索，未收录名称仅查本机索引和补充目录")
	}
	if len(warnings) > 0 {
		out["note"] = strings.Join(warnings, "；")
	}
	if n == 0 {
		out["grade"] = "candidate"
	}
	return out, nil
}
