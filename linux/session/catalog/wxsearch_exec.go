// External wx-search sidecar integration. The Linux target invokes the
// standalone wx-search binary, which reads the wxapkg-dump account store and
// calls WeChat's own mini-program search through iLink runtime transfer.
package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const wxSearchTimeout = 30 * time.Second

// WXSearchSearcher invokes the external wx-search binary for one keyword.
type WXSearchSearcher struct {
	Exe        string
	Store      string
	ServiceURL string
	Timeout    time.Duration
}

// NewWXSearchSearcher returns a searcher bound to exe and the account store.
func NewWXSearchSearcher(exe, store string) *WXSearchSearcher {
	return &WXSearchSearcher{Exe: strings.TrimSpace(exe), Store: strings.TrimSpace(store)}
}

// LocateWXSearch finds the wx-search executable. Order: WMPF_WX_SEARCH, the
// running executable's directory (and bin/), <dataDir>/bin, the newest
// <dataDir>/bin/versions/* bundle, then PATH. Both wx-search and (for
// cross-platform builds) wx-search.exe are probed.
func LocateWXSearch(dataDir string) string {
	if v := strings.TrimSpace(os.Getenv("WMPF_WX_SEARCH")); v != "" {
		if wxExecutableFile(v) {
			return v
		}
	}
	names := []string{"wx-search"}
	if filepath.Separator == '\\' {
		names = []string{"wx-search.exe", "wx-search"}
	}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		for _, name := range names {
			for _, candidate := range []string{filepath.Join(dir, name), filepath.Join(dir, "bin", name)} {
				if wxExecutableFile(candidate) {
					return candidate
				}
			}
		}
	}
	if strings.TrimSpace(dataDir) != "" {
		for _, name := range names {
			candidate := filepath.Join(dataDir, "bin", name)
			if wxExecutableFile(candidate) {
				return candidate
			}
		}
		versionRoot := filepath.Join(dataDir, "bin", "versions")
		entries, err := os.ReadDir(versionRoot)
		if err == nil {
			type cand struct {
				path string
				mod  time.Time
			}
			var found []cand
			for _, entry := range entries {
				if !entry.IsDir() {
					continue
				}
				for _, name := range names {
					path := filepath.Join(versionRoot, entry.Name(), name)
					if info, err := os.Stat(path); err == nil && !info.IsDir() {
						found = append(found, cand{path: path, mod: info.ModTime()})
					}
				}
			}
			if len(found) > 0 {
				sort.Slice(found, func(i, j int) bool { return found[i].mod.After(found[j].mod) })
				return found[0].path
			}
		}
	}
	for _, name := range names {
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
	}
	return ""
}

func wxExecutableFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// Available reports whether both the executable and account.json exist.
func (s *WXSearchSearcher) Available() bool {
	return s.UnavailableReason() == ""
}

// UnavailableReason explains why the searcher cannot run, or returns "".
func (s *WXSearchSearcher) UnavailableReason() string {
	if s == nil || strings.TrimSpace(s.Exe) == "" || !wxExecutableFile(s.Exe) {
		return "微信搜索不可用：本机未安装 wx-search，该来源不存在"
	}
	if strings.TrimSpace(s.ServiceURL) != "" {
		provider, err := wxServiceAccountProvider(s.ServiceURL)
		if err != nil {
			return "微信搜索不可用：账号服务不可用，请先启动授权服务并扫码登录"
		}
		switch provider {
		case "":
			return "微信搜索不可用：当前没有已选中的账号，请先扫码登录"
		case "gameassist", "game_assist", "qqbrowser", "qq":
			return "微信搜索不可用：当前保存的是已隐藏渠道账号，请先使用电脑管家扫码登录"
		}
		return ""
	}
	if strings.TrimSpace(s.Store) == "" {
		return "微信搜索不可用：未配置账号目录（缺少 account.json）"
	}
	info, err := os.Stat(filepath.Join(s.Store, "account.json"))
	if err != nil || info.IsDir() {
		return "微信搜索不可用：账号目录里没有 account.json，请先扫码登录"
	}
	return ""
}

// wxServiceAccountProvider asks wx-dump for the selected account's channel so
// the search sidecar never needs to read account.json.
func wxServiceAccountProvider(baseURL string) (string, error) {
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: nil}}
	resp, err := client.Get(strings.TrimRight(strings.TrimSpace(baseURL), "/") + "/api/ilink/status")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", errors.New("status request failed")
	}
	var envelope struct {
		OK   bool `json:"ok"`
		Data struct {
			Account *struct {
				Provider string `json:"provider"`
			} `json:"account"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		return "", err
	}
	if !envelope.OK {
		return "", errors.New("status rejected")
	}
	if envelope.Data.Account == nil {
		return "", nil
	}
	return strings.ToLower(strings.TrimSpace(envelope.Data.Account.Provider)), nil
}

// wxSearchPayload mirrors the one-line JSON wx-search prints.
type wxSearchPayload struct {
	OK      bool   `json:"ok"`
	Source  string `json:"source"`
	Keyword string `json:"keyword"`
	Count   int    `json:"count"`
	Items   []struct {
		AppID    string `json:"appid"`
		Name     string `json:"name"`
		Username string `json:"username"`
		Desc     string `json:"desc"`
		Icon     string `json:"icon"`
		Refer    string `json:"refer"`
	} `json:"items"`
	Session      string `json:"session"`
	CacheSeconds any    `json:"cache_seconds"`
	Stage        string `json:"stage"`
	Code         any    `json:"code"`
	Error        string `json:"error"`
}

// SearchApplets implements AppletSearcher with the default limit.
func (s *WXSearchSearcher) SearchApplets(ctx context.Context, keyword string) (*WechatSearchResult, error) {
	return s.SearchAppletsScoped(ctx, keyword, 30, "")
}

// SearchAppletsScoped runs wx-search with --limit and optional --appid.
func (s *WXSearchSearcher) SearchAppletsScoped(ctx context.Context, keyword string, limit int, appid string) (*WechatSearchResult, error) {
	if reason := s.UnavailableReason(); reason != "" {
		return nil, errors.New(reason)
	}
	keyword = strings.TrimSpace(keyword)
	if keyword == "" {
		return nil, errors.New("关键词不能为空")
	}
	if strings.HasPrefix(keyword, "-") {
		return nil, errors.New("关键词不能以 '-' 开头")
	}
	if limit < 1 {
		limit = 30
	}
	if limit > wechatMaxLimit {
		limit = wechatMaxLimit
	}
	appid = strings.TrimSpace(appid)
	if appid != "" && strings.HasPrefix(appid, "-") {
		return nil, errors.New("appid 参数不合法")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = wxSearchTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := []string{"--store", s.Store, "--keyword", keyword,
		"--limit", strconv.Itoa(limit), "--json"}
	if appid != "" {
		args = append(args, "--appid", appid)
	}
	cmd := exec.CommandContext(runCtx, s.Exe, args...)
	env := append(os.Environ(), "WXAPKG_REMOTE_HOME="+s.Store)
	if strings.TrimSpace(s.ServiceURL) != "" {
		env = append(env, "WX_DUMP_URL="+strings.TrimRight(strings.TrimSpace(s.ServiceURL), "/"))
	}
	cmd.Env = env
	cmd.WaitDelay = 500 * time.Millisecond
	hideWXSearchWindow(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	if runCtx.Err() != nil && runErr != nil && ctx.Err() == nil {
		return nil, fmt.Errorf("wx-search 执行超时（%s）", timeout)
	}

	line := firstNonEmptyLine(stdout.String())
	if line == "" {
		if runErr != nil {
			detail := strings.TrimSpace(stderr.String())
			if detail == "" {
				detail = runErr.Error()
			}
			return nil, fmt.Errorf("wx-search 执行失败: %s", detail)
		}
		return nil, errors.New("wx-search 没有输出 JSON")
	}
	var payload wxSearchPayload
	if err := json.Unmarshal([]byte(line), &payload); err != nil {
		return nil, fmt.Errorf("wx-search 输出无法解析: %w", err)
	}
	result := &WechatSearchResult{
		Keyword:      keyword,
		Total:        payload.Count,
		CacheSeconds: payload.CacheSeconds,
		Stage:        payload.Stage,
		Code:         payload.Code,
		Session:      payload.Session,
		Applets:      make([]WechatApplet, 0, len(payload.Items)),
	}
	for _, item := range payload.Items {
		result.Applets = append(result.Applets, WechatApplet{
			AppID: item.AppID, Name: item.Name, Username: item.Username,
			Desc: item.Desc, Icon: item.Icon, Refer: item.Refer,
		})
	}
	if len(result.Applets) > payload.Count && payload.Count > 0 {
		result.Total = len(result.Applets)
	}
	if !payload.OK {
		msg := strings.TrimSpace(payload.Error)
		if msg == "" {
			if runErr != nil {
				msg = "wx-search 执行失败: " + runErr.Error()
			} else {
				msg = "微信搜索返回失败"
			}
		}
		return result, errors.New(msg)
	}
	if runErr != nil {
		return nil, fmt.Errorf("wx-search 执行失败: %w", runErr)
	}
	return result, nil
}

func firstNonEmptyLine(text string) string {
	for _, line := range strings.Split(text, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
