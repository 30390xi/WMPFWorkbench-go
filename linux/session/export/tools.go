package export

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"wmpf-lab/session/dumpclient"
	"wmpf-lab/session/toolkit"
)

const (
	exportDesc   = "提交一个任意小程序包导出任务（异步，立即返回 task_id，不会阻塞 agent）。appid 与 username 二选一必填；version_type: 0 正式(默认)、1 体验、2 开发、999 预览；version 为空取最新；提交后用 export_status 查询进度与最终结果。"
	exportSchema = `{"type":"object","title":"参数","properties":{"appid":{"type":"string","default":"","title":"AppID","description":"目标 AppID"},"username":{"type":"string","default":"","title":"用户名","description":"小程序用户名"},"out_dir":{"type":"string","default":"","title":"输出目录","description":"输出目录"},"version_type":{"type":"integer","default":0,"enum":[0,1,2,999],"title":"版本类型","description":"版本类型"},"version":{"type":"string","default":"","title":"版本","description":"版本号"},"all_packages":{"type":"boolean","default":false,"title":"全部包","description":"是否导出全部分包"},"concurrency":{"type":"integer","default":3,"title":"并发数","description":"并发下载分包数（默认 3，范围 1-8）"},"unpack":{"type":"boolean","default":true,"title":"解包","description":"是否解包"},"beautify":{"type":"boolean","default":false,"title":"美化","description":"是否美化"},"session_id":{"type":"string","description":"运行会话 ID","title":"会话 ID"},"source":{"type":"string","enum":["auto","runtime_profile","appstore"],"default":"auto","description":"数据来源","title":"来源"}},"anyOf":[{"required":["appid"]},{"required":["username"]}]}`

	statusDesc   = "查询小程序包导出任务的进度与结果。\naction=status：带 task_id 查单个任务；留空查最近一个任务。\n任务 state 为 queued/running/done/failed/cancelled，phase 描述当前阶段，elapsed_ms 为耗时；done 时 result 含 out_dir/unpacked_dir/packages。\naction=list 列出最近任务，action=cancel 取消任务。"
	statusSchema = `{"type":"object","title":"参数","properties":{"action":{"type":"string","default":"status","enum":["status","list","cancel"],"title":"动作","description":"操作类型"},"task_id":{"type":"string","default":"","title":"任务 ID","description":"任务 ID"},"limit":{"type":"integer","default":10,"title":"数量","description":"返回数量上限"}}}`
)

var appIDPattern = regexp.MustCompile(`^wx[0-9a-f]{16}$`)

// PathGuard lists directories an explicit export out_dir must stay clear of.
type PathGuard struct {
	// Exact paths cannot be named directly or be ancestors of out_dir.
	Exact []string
	// NoWriteInside paths cannot contain out_dir.
	NoWriteInside []string
}

// ToolConfig wires export_mini_program/export_status to a sidecar client.
type ToolConfig struct {
	Manager       *Manager
	Client        *dumpclient.Client
	DefaultDir    string
	Guard         PathGuard
	ActiveAppID   func(ctx context.Context, sessionID string) string
	DecryptStatus func(id string) map[string]any
}

// Register adds export_mini_program and export_status to add.
func Register(add toolkit.Adder, cfg ToolConfig) {
	t := &tools{cfg: cfg}
	add.Add(toolkit.Tool{Name: "export_mini_program", Description: exportDesc, Schema: exportSchema, Call: t.start})
	add.Add(toolkit.Tool{Name: "export_status", Description: statusDesc, Schema: statusSchema, Call: t.status})
}

type tools struct {
	cfg ToolConfig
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
	var extra any
	if err := dec.Decode(&extra); err == nil {
		return errors.New("arguments: unexpected trailing data")
	}
	return nil
}

func blocked(reason string) map[string]any {
	return map[string]any{"ok": false, "grade": "blocked", "reason": reason}
}

func (t *tools) start(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		AppID       string `json:"appid"`
		Username    string `json:"username"`
		OutDir      string `json:"out_dir"`
		VersionType int    `json:"version_type"`
		Version     string `json:"version"`
		AllPackages bool   `json:"all_packages"`
		Concurrency int    `json:"concurrency"`
		Unpack      *bool  `json:"unpack"`
		Beautify    bool   `json:"beautify"`
		SessionID   string `json:"session_id"`
		Source      string `json:"source"`
	}
	if err := decodeArguments(raw, &args); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	appid := strings.TrimSpace(args.AppID)
	if appid == "" && t.cfg.ActiveAppID != nil {
		appid = strings.TrimSpace(t.cfg.ActiveAppID(ctx, args.SessionID))
	}
	username := strings.TrimSpace(args.Username)
	if appid == "" && username == "" {
		return blocked("appid 或 username 必填"), nil
	}
	if appid != "" && !appIDPattern.MatchString(appid) {
		return blocked("appid 格式应为 wx + 16 位十六进制"), nil
	}
	source := strings.ToLower(strings.TrimSpace(args.Source))
	switch source {
	case "", "auto", "runtime_profile", "appstore":
	default:
		return blocked("source 仅支持 auto、runtime_profile 或 appstore"), nil
	}
	switch args.VersionType {
	case 0, 1, 2, 999:
	default:
		return blocked("version_type 仅支持 0、1、2 或 999"), nil
	}
	concurrency := args.Concurrency
	switch {
	case concurrency == 0:
		concurrency = 3
	case concurrency < 1:
		concurrency = 3
	case concurrency > 8:
		concurrency = 8
	}
	unpack := true
	if args.Unpack != nil {
		unpack = *args.Unpack
	}
	dir := strings.TrimSpace(args.OutDir)
	if dir != "" {
		if !filepath.IsAbs(dir) {
			return blocked("out_dir 必须是绝对路径"), nil
		}
	} else {
		dir = t.cfg.DefaultDir
		if strings.TrimSpace(dir) == "" {
			return blocked("未配置默认导出目录"), nil
		}
	}
	clean, err := validateOutDir(dir, t.cfg.Guard)
	if err != nil {
		return blocked(err.Error()), nil
	}
	if t.cfg.Client == nil || t.cfg.Manager == nil {
		return map[string]any{
			"ok": false, "grade": "blocked",
			"reason": "wxapkg-dump 服务不可用: 当前未启用 sidecar（legacy 登录模式不提供远端下载）",
		}, nil
	}
	if err := t.cfg.Client.Ensure(ctx); err != nil {
		return map[string]any{
			"ok": false, "grade": "blocked",
			"reason": "wxapkg-dump 服务不可用: " + err.Error(),
			"exe":    t.cfg.Client.ResolveExe(),
			"base":   t.cfg.Client.BaseURL(),
		}, nil
	}
	started, err := t.cfg.Manager.Start(ctx, Options{
		AppID: appid, Username: username, Out: clean,
		VersionType: args.VersionType, Version: strings.TrimSpace(args.Version),
		AllPackages: args.AllPackages, Concurrency: concurrency,
		Unpack: unpack, Beautify: args.Beautify,
	})
	if err != nil {
		return blocked(err.Error()), nil
	}
	started["grade"] = "confirmed"
	started["appid"] = appid
	started["username"] = username
	started["out_dir"] = clean
	return started, nil
}

func (t *tools) status(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		Action string `json:"action"`
		ID     string `json:"task_id"`
		Limit  int    `json:"limit"`
	}
	if err := decodeArguments(raw, &args); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	action := strings.ToLower(strings.TrimSpace(args.Action))
	if action == "" {
		action = "status"
	}
	if t.cfg.Manager == nil {
		return map[string]any{"ok": false, "reason": "导出任务服务未初始化"}, nil
	}
	id := strings.TrimSpace(args.ID)
	switch action {
	case "list":
		limit := args.Limit
		if limit <= 0 {
			limit = 10
		}
		if limit > 20 {
			limit = 20
		}
		return map[string]any{"ok": true, "items": t.cfg.Manager.List(limit)}, nil
	case "cancel":
		return t.cfg.Manager.Cancel(id), nil
	case "status":
		res := t.cfg.Manager.Status(id)
		if res["ok"] != true && id != "" && t.cfg.DecryptStatus != nil {
			if job := t.cfg.DecryptStatus(id); job != nil {
				job["task_source"] = "decrypt_wxapkg"
				if _, exists := job["note"]; !exists {
					job["note"] = "该 task_id 属于 decrypt_wxapkg 任务，已自动代理返回进度（后续可直接调 decrypt_wxapkg(action=\"status\")）"
				}
				return job, nil
			}
		}
		return res, nil
	default:
		return nil, fmt.Errorf("expected status, list or cancel")
	}
}

func validateOutDir(dir string, guard PathGuard) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	clean, err := resolvePath(abs)
	if err != nil {
		return "", err
	}
	if filepath.Dir(clean) == clean {
		return "", errors.New("导出目录不能是程序根目录或磁盘根目录")
	}
	for _, p := range guard.Exact {
		if strings.TrimSpace(p) == "" {
			continue
		}
		g, err := resolvePath(p)
		if err != nil {
			continue
		}
		if strings.EqualFold(clean, g) {
			return "", fmt.Errorf("导出目录不能是受保护目录：%s", p)
		}
		if within(clean, g) {
			return "", fmt.Errorf("导出目录不能包含受保护目录：%s", p)
		}
	}
	for _, p := range guard.NoWriteInside {
		if strings.TrimSpace(p) == "" {
			continue
		}
		g, err := resolvePath(p)
		if err != nil {
			continue
		}
		if strings.EqualFold(clean, g) || within(g, clean) {
			return "", fmt.Errorf("导出目录不能位于受保护目录：%s", p)
		}
	}
	return clean, nil
}

func resolvePath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(real), nil
	}
	parts := []string{}
	cur := abs
	for {
		if _, err := os.Lstat(cur); err == nil {
			real, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return "", err
			}
			for i := len(parts) - 1; i >= 0; i-- {
				real = filepath.Join(real, parts[i])
			}
			return filepath.Clean(real), nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(abs), nil
		}
		parts = append(parts, filepath.Base(cur))
		cur = parent
	}
}

func within(base, path string) bool {
	rel, err := filepath.Rel(strings.ToLower(base), strings.ToLower(path))
	return err == nil && (rel == "." || rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}
