// Package wechat wraps the optional wx-search sidecar, which calls WeChat's own
// "search Mini Programs" service through the iLink runtime-transfer channel.
//
// The sidecar is deliberately not embedded in the build: it is a separate,
// locally-built executable that a user may or may not place next to the app.
// When it is absent the workbench falls back to the 应用宝 online search or the
// local index, and nothing else changes.
package wechat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Searcher invokes the sidecar for one keyword at a time.
type Searcher struct {
	Exe   string
	Store string
}

// Locate finds wx-search.exe. Order: explicit env override, the executable's
// own directory, <data>/bin, then the newest versioned bundle directory.
func Locate(dataDir string) string {
	if v := strings.TrimSpace(os.Getenv("WMPF_WX_SEARCH")); v != "" {
		if fileExists(v) {
			return v
		}
	}
	if exe, err := os.Executable(); err == nil {
		candidate := filepath.Join(filepath.Dir(exe), "wx-search.exe")
		if fileExists(candidate) {
			return candidate
		}
	}
	if dataDir != "" {
		candidate := filepath.Join(dataDir, "bin", "wx-search.exe")
		if fileExists(candidate) {
			return candidate
		}
		// Versioned bundle directories: pick the most recently modified.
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
				path := filepath.Join(versionRoot, entry.Name(), "wx-search.exe")
				if info, err := os.Stat(path); err == nil {
					found = append(found, cand{path: path, mod: info.ModTime()})
				}
			}
			if len(found) > 0 {
				sort.Slice(found, func(i, j int) bool { return found[i].mod.After(found[j].mod) })
				return found[0].path
			}
		}
	}
	return ""
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// Available reports whether the sidecar, an account store and a supported
// visible account all exist.
func (s *Searcher) Available() bool {
	return s.UnavailableReason() == ""
}

// UnavailableReason explains why the sidecar cannot search, or returns "".
func (s *Searcher) UnavailableReason() string {
	if s == nil || s.Exe == "" || !fileExists(s.Exe) {
		return "微信搜索不可用：本机未安装 wx-search.exe，该来源不存在"
	}
	if s.Store == "" {
		return "微信搜索不可用：账号目录里没有 account.json，请先使用电脑管家扫码登录"
	}
	provider, err := storeAccountProvider(filepath.Join(s.Store, "account.json"))
	if err != nil {
		return "微信搜索不可用：账号目录里没有可用的 account.json，请先使用电脑管家扫码登录"
	}
	switch provider {
	case "gameassist", "game_assist", "qqbrowser", "qq":
		return "微信搜索不可用：当前保存的是已隐藏渠道账号，请先使用电脑管家扫码登录"
	}
	return ""
}

// storeAccountProvider reads the channel of the active account.json.
func storeAccountProvider(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return "", err
	}
	acc, _ := root["account"].(map[string]any)
	if acc == nil {
		acc = root
	}
	provider := strings.ToLower(strings.TrimSpace(asString(acc["provider"])))
	sess, _ := acc["session"].(map[string]any)
	if provider == "" && sess != nil {
		if creds, ok := sess["credentials"].(map[string]any); ok {
			provider = strings.ToLower(strings.TrimSpace(asString(creds["provider"])))
		}
		if provider == "" {
			provider = strings.ToLower(strings.TrimSpace(asString(sess["provider"])))
		}
	}
	return provider, nil
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// ensurePCMgrSessionRouting upgrades legacy PC Manager account.json records
// with the session routing fields wx-search reads; the Rust sidecar defaults
// to App Store when session.provider is missing.
func ensurePCMgrSessionRouting(store string) {
	path := filepath.Join(store, "account.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return
	}
	acc, _ := root["account"].(map[string]any)
	if acc == nil {
		acc = root
	}
	provider := strings.ToLower(strings.TrimSpace(asString(acc["provider"])))
	sess, _ := acc["session"].(map[string]any)
	if sess == nil {
		return
	}
	if provider == "" {
		if creds, ok := sess["credentials"].(map[string]any); ok {
			provider = strings.ToLower(strings.TrimSpace(asString(creds["provider"])))
		}
		if provider == "" {
			provider = strings.ToLower(strings.TrimSpace(asString(sess["provider"])))
		}
	}
	if provider != "pcmgr" {
		return
	}
	changed := false
	set := func(key string, value any) {
		if existing, ok := sess[key]; ok && existing != nil && existing != "" {
			return
		}
		sess[key] = value
		changed = true
	}
	set("provider", "pcmgr")
	set("ilink_app_id", "ilinkapp_060000b7b93f6c")
	set("host", "shortcloud.weixin.com")
	set("client_ver", float64(671092786))
	if !changed {
		return
	}
	encoded, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return
	}
	encoded = append(encoded, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(path), ".account-*.tmp")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		return
	}
	_ = tmp.Chmod(0o600)
	if err := tmp.Close(); err != nil {
		return
	}
	_ = os.Rename(tmpName, path)
}

// Search runs the sidecar and returns its normalised JSON payload. appid is the
// host appid used by the transfer envelope; pass the caller's active mini
// program so a machine that never installed the built-in default still works.
func (s *Searcher) Search(ctx context.Context, keyword string, limit int, appid string) (map[string]any, error) {
	if reason := s.UnavailableReason(); reason != "" {
		return nil, errors.New(reason)
	}
	ensurePCMgrSessionRouting(s.Store)
	keyword = strings.TrimSpace(keyword)
	if keyword == "" {
		return nil, errors.New("关键词不能为空")
	}
	if limit < 1 || limit > 50 {
		limit = 30
	}
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	if strings.HasPrefix(keyword, "-") {
		return nil, errors.New("关键词不能以 '-' 开头")
	}
	appid = strings.TrimSpace(appid)
	if appid != "" && strings.HasPrefix(appid, "-") {
		return nil, errors.New("appid 参数不合法")
	}
	args := []string{"--store", s.Store, "--keyword", keyword,
		"--limit", itoa(limit), "--json"}
	if appid != "" {
		args = append(args, "--appid", appid)
	}
	cmd := exec.CommandContext(runCtx, s.Exe, args...)
	cmd.Env = append(os.Environ(), "WXAPKG_REMOTE_HOME="+s.Store)
	hideWindow(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()

	payload := map[string]any{}
	if trimmed := strings.TrimSpace(stdout.String()); trimmed != "" {
		// The sidecar prints exactly one JSON line.
		line := trimmed
		if idx := strings.IndexByte(trimmed, '\n'); idx >= 0 {
			line = trimmed[:idx]
		}
		if jsonErr := json.Unmarshal([]byte(line), &payload); jsonErr != nil {
			return nil, errors.New("wx-search 输出无法解析: " + jsonErr.Error())
		}
	}
	if err != nil && len(payload) == 0 {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = err.Error()
		}
		return nil, errors.New("wx-search 执行失败: " + detail)
	}
	if ok, _ := payload["ok"].(bool); !ok {
		msg, _ := payload["error"].(string)
		if msg == "" {
			msg = "微信搜索返回失败"
		}
		return payload, errors.New(msg)
	}
	return payload, nil
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var buf [8]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
