// Package scan finds secrets and personal data in restored mini-program
// source: rule management, a directory scan, and the reports of the latest
// scan. Snippets and matches leave the secrets masked.
package scan

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"wmpf-lab/session/toolkit"
)

// Config wires the scan tools to the lab.
type Config struct {
	// StateDir holds scan-rules.json and the latest reports. Empty means
	// scan-rules.json under the user cache.
	StateDir string
	// ActiveAppID returns the appid a session shows, or "".
	ActiveAppID func(sessionID string) string
	// Source resolves the default target of scan.run: the restored project
	// of an appid, and the decrypt task to start when there is none. Without
	// it scan.run needs path.
	Source Source
}

// Source is the restored-source side of the lab, as scan.run needs it.
type Source interface {
	// NewestUnpackedDir returns the restored project directory of appid, or "".
	NewestUnpackedDir(appid string) string
	// StartDecrypt starts decrypting appid and returns what decrypt_wxapkg
	// returns for start.
	StartDecrypt(appid string) map[string]any
}

// Service answers the scan tools.
type Service struct {
	cfg      Config
	dir      string
	mu       sync.Mutex
	defaults []Rule
}

// New validates cfg and makes sure its state directory exists.
func New(cfg Config) (*Service, error) {
	dir := cfg.StateDir
	if dir == "" {
		cache, err := os.UserCacheDir()
		if err != nil {
			return nil, err
		}
		dir = filepath.Join(cache, "wmpf-lab", "scan")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return nil, err
	}
	return &Service{cfg: cfg, dir: abs, defaults: defaultRules()}, nil
}

// Register adds scan.rules, scan.run and scan.report to add, wired to cfg.
func Register(add toolkit.Adder, cfg Config) (*Service, error) {
	s, err := New(cfg)
	if err != nil {
		return nil, err
	}
	add.Add(toolkit.Tool{Name: "scan.rules", Description: rulesDesc, Schema: rulesSchema, Call: s.rules})
	add.Add(toolkit.Tool{Name: "scan.run", Description: runDesc, Schema: runSchema, Call: s.run})
	add.Add(toolkit.Tool{Name: "scan.report", Description: reportDesc, Schema: reportSchema, Call: s.report})
	return s, nil
}

// Rule is one scan rule: a regular expression and how bad a hit is.
type Rule struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Pattern  string `json:"pattern"`
	Severity string `json:"severity"`
	Enabled  bool   `json:"enabled"`
}

// The rule set of the reference workbench; the ids are its ids.
func defaultRules() []Rule {
	return []Rule{
		{ID: "private-key", Name: "私钥文件", Pattern: `-----BEGIN (?:RSA |EC |OPENSSH |DSA )?PRIVATE KEY-----`, Severity: "high", Enabled: true},
		{ID: "aws-key", Name: "AWS Access Key", Pattern: `AKIA[0-9A-Z]{16}`, Severity: "high", Enabled: true},
		{ID: "aws-secret", Name: "AWS Secret Key", Pattern: `(?i)aws_?secret_?access_?key\s*[:=]\s*['"][^'"]{20,}['"]`, Severity: "high", Enabled: true},
		{ID: "github-pat", Name: "GitHub Token", Pattern: `gh[pousr]_[A-Za-z0-9]{20,}`, Severity: "high", Enabled: true},
		{ID: "gitlab-pat", Name: "GitLab Token", Pattern: `glpat-[A-Za-z0-9_-]{20,}`, Severity: "high", Enabled: true},
		{ID: "google-api-key", Name: "Google API Key", Pattern: `AIza[0-9A-Za-z_-]{35}`, Severity: "high", Enabled: true},
		{ID: "slack-token", Name: "Slack Token", Pattern: `xox[baprs]-[0-9A-Za-z-]{10,}`, Severity: "high", Enabled: true},
		{ID: "stripe-key", Name: "Stripe Secret Key", Pattern: `sk_live_[0-9A-Za-z]{16,}`, Severity: "high", Enabled: true},
		{ID: "aliyun-ak", Name: "阿里云 AccessKey", Pattern: `LTAI[0-9A-Za-z]{12,}`, Severity: "high", Enabled: true},
		{ID: "tencent-ak", Name: "腾讯云 SecretId", Pattern: `AKID[0-9A-Za-z]{13,}`, Severity: "high", Enabled: true},
		{ID: "openai-key", Name: "OpenAI Key", Pattern: `sk-(?:proj-)?[A-Za-z0-9_-]{20,}`, Severity: "high", Enabled: true},
		{ID: "anthropic-key", Name: "Anthropic Key", Pattern: `sk-ant-[A-Za-z0-9_-]{20,}`, Severity: "high", Enabled: true},
		{ID: "npm-token", Name: "npm Token", Pattern: `npm_[A-Za-z0-9]{30,}`, Severity: "high", Enabled: true},
		{ID: "jwt", Name: "JWT Token", Pattern: `eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`, Severity: "medium", Enabled: true},
		{ID: "bearer", Name: "Bearer Token", Pattern: `(?i)bearer\s+[A-Za-z0-9._-]{20,}`, Severity: "medium", Enabled: true},
		{ID: "basic-auth", Name: "Basic Authorization", Pattern: `(?i)authorization\s*[:=]\s*['"]?basic\s+[A-Za-z0-9+/=]{10,}`, Severity: "high", Enabled: true},
		{ID: "db-url", Name: "数据库连接串", Pattern: `(?i)(mysql|postgres|postgresql|mongodb|redis)://[^\s'"]+:[^\s'"]+@`, Severity: "high", Enabled: true},
		{ID: "jdbc-url", Name: "JDBC 连接串", Pattern: `jdbc:[a-z]+://[^\s'"]+`, Severity: "medium", Enabled: true},
		{ID: "firebase-url", Name: "Firebase 地址", Pattern: `https://[a-z0-9-]+\.firebaseio\.com`, Severity: "medium", Enabled: true},
		{ID: "wechat-appsecret", Name: "微信 AppSecret", Pattern: `(?i)app_?secret\s*[:=]\s*['"][0-9a-f]{32}['"]`, Severity: "high", Enabled: true},
		{ID: "secret-assignment", Name: "密钥赋值", Pattern: `(?i)(api[_-]?key|secret|token|password|passwd|access[_-]?key)\s*[:=]\s*['"][^'"]{8,}['"]`, Severity: "medium", Enabled: true},
		{ID: "private-token-field", Name: "私有 Token 字段", Pattern: `(?i)["']?(private[_-]?token|client[_-]?secret|refresh[_-]?token)["']?\s*[:=]\s*['"][^'"]{8,}['"]`, Severity: "medium", Enabled: true},
		{ID: "email", Name: "邮箱地址", Pattern: `[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`, Severity: "low", Enabled: true},
		{ID: "cn-id", Name: "身份证号", Pattern: `[1-9][0-9]{5}(?:19|20)[0-9]{2}(?:0[1-9]|1[0-2])(?:0[1-9]|[12][0-9]|3[01])[0-9]{3}[0-9Xx]`, Severity: "high", Enabled: true},
		{ID: "cn-phone", Name: "手机号", Pattern: `\b1[3-9][0-9]{9}\b`, Severity: "low", Enabled: true},
		{ID: "ipv4", Name: "IPv4 地址", Pattern: `\b(?:25[0-5]|2[0-4][0-9]|1?[0-9]{1,2})(?:\.(?:25[0-5]|2[0-4][0-9]|1?[0-9]{1,2})){3}\b`, Severity: "info", Enabled: true},
	}
}

func (s *Service) rulesPath() string  { return filepath.Join(s.dir, "scan-rules.json") }
func (s *Service) reportPath() string { return filepath.Join(s.dir, "scan-report.html") }
func (s *Service) reportJSON() string { return filepath.Join(s.dir, "scan-report.json") }

func (s *Service) readRules() ([]Rule, error) {
	raw, err := os.ReadFile(s.rulesPath())
	if os.IsNotExist(err) {
		return slices.Clone(s.defaults), nil
	}
	if err != nil {
		return nil, err
	}
	rules := []Rule{}
	if err := json.Unmarshal(raw, &rules); err != nil {
		return nil, fmt.Errorf("scan-rules.json 不是规则列表：%w", err)
	}
	return rules, nil
}

func (s *Service) writeRules(rules []Rule) error {
	raw, err := json.MarshalIndent(rules, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(s.rulesPath(), raw)
}

func (s *Service) rules(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		Action   string  `json:"action"`
		ID       string  `json:"id"`
		Name     string  `json:"name"`
		Pattern  *string `json:"pattern"`
		Severity string  `json:"severity"`
		Enabled  *bool   `json:"enabled"`
	}
	if err := projectArgs(raw, &args); err != nil {
		return nil, err
	}
	args.ID, args.Name = strings.TrimSpace(args.ID), strings.TrimSpace(args.Name)
	if args.Pattern != nil {
		if strings.TrimSpace(*args.Pattern) == "" {
			return nil, errors.New("pattern 不能为空")
		}
		re, err := regexp.Compile(*args.Pattern)
		if err != nil || re.MatchString("") {
			return nil, errors.New("请提供合法且不匹配空字符串的正则表达式")
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rules, err := s.readRules()
	if err != nil {
		return nil, err
	}
	idx := -1
	var rule Rule
	switch args.Action {
	case "", "list":
		if args.ID != "" || args.Name != "" || args.Pattern != nil || args.Enabled != nil || args.Severity != "" {
			return nil, errors.New("list 不接受规则参数")
		}
		return map[string]any{"rules": rules}, nil
	case "add":
		if args.Pattern == nil || args.ID != "" {
			return nil, errors.New("add 需要 pattern，id 由系统生成")
		}
		rule = Rule{ID: newRuleID(), Name: "custom", Enabled: true, Severity: "info"}
	case "update", "remove":
		if args.ID == "" && args.Name == "" {
			return nil, errors.New("请指定规则 id 或名称")
		}
		for i, candidate := range rules {
			if args.ID != "" && args.ID == candidate.ID || args.ID == "" && args.Name == candidate.Name {
				if idx >= 0 {
					return nil, errors.New("规则重名，请指定 id")
				}
				idx = i
			}
		}
		if idx < 0 {
			return nil, errors.New("规则不存在")
		}
		rule = rules[idx]
		if args.Action == "remove" {
			if args.ID != "" && args.Name != "" || args.Enabled != nil || args.Pattern != nil || args.Severity != "" {
				return nil, errors.New("remove 仅接受 id 或名称")
			}
			if err := s.writeRules(slices.Delete(rules, idx, idx+1)); err != nil {
				return nil, err
			}
			return map[string]any{"ok": true, "id": rule.ID}, nil
		}
		if args.Pattern == nil && args.Severity == "" && args.Enabled == nil && (args.ID == "" || args.Name == "") {
			return nil, errors.New("请提供要修改的字段")
		}
	default:
		return nil, errors.New("action 必须为 list、add、update 或 remove")
	}
	if args.Name != "" {
		rule.Name = args.Name
	}
	if args.Pattern != nil {
		rule.Pattern = *args.Pattern
	}
	if args.Severity != "" {
		rule.Severity = args.Severity
	}
	if args.Enabled != nil {
		rule.Enabled = *args.Enabled
	}
	if args.Action == "add" {
		rules = append(rules, rule)
	} else {
		rules[idx] = rule
	}
	if err := s.writeRules(rules); err != nil {
		return nil, err
	}
	return map[string]any{"rule": rule}, nil
}

func newRuleID() string {
	var b [6]byte
	rand.Read(b[:])
	return "rule-" + hex.EncodeToString(b[:])
}

func (s *Service) run(ctx context.Context, raw json.RawMessage) (any, error) {
	args, err := decode(raw)
	if err != nil {
		return nil, err
	}
	root := strings.TrimSpace(str(args, "path"))
	appid, version := strings.TrimSpace(str(args, "appid")), strings.TrimSpace(str(args, "version"))
	if root == "" {
		if appid == "" && s.cfg.ActiveAppID != nil {
			appid = strings.TrimSpace(s.cfg.ActiveAppID(str(args, "session_id")))
		}
		switch {
		case appid == "":
			return map[string]any{"ok": false, "reason": "当前没有打开的小程序，无法确定扫描目标"}, nil
		case s.cfg.Source == nil:
			return map[string]any{"ok": false, "reason": "没有可默认扫描的已还原源码：传 path 指向工程目录"}, nil
		}
		if root = s.cfg.Source.NewestUnpackedDir(appid); root == "" {
			return map[string]any{
				"ok":      false,
				"action":  "decrypt_started",
				"appid":   appid,
				"task":    s.cfg.Source.StartDecrypt(appid),
				"message": "当前小程序尚未还原源码，已自动提交解密任务；完成后再扫描。",
			}, nil
		}
	} else {
		abs, err := filepath.Abs(root)
		if err != nil {
			return nil, err
		}
		root = abs
	}
	findings, files, err := s.scan(ctx, root)
	if err != nil {
		return nil, err
	}
	report, err := s.writeReport(root, appid, version, findings, files)
	if err != nil {
		return nil, err
	}
	return report.response(false), nil
}

// report returns the latest report: its JSON by default, the HTML report
// path like the reference workbench with format=html.
func (s *Service) report(ctx context.Context, raw json.RawMessage) (any, error) {
	args, err := decode(raw)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, err := os.ReadFile(s.reportJSON())
	if os.IsNotExist(err) {
		return map[string]any{"exists": false, "report": "", "report_json": ""}, nil
	}
	if err != nil {
		return nil, err
	}
	var report Report
	if err := json.Unmarshal(stored, &report); err != nil {
		return nil, fmt.Errorf("scan-report.json 不是扫描报告：%w", err)
	}
	if strings.EqualFold(strings.TrimSpace(str(args, "format")), "html") {
		return report.response(true), nil
	}
	return &report, nil
}

func decode(raw json.RawMessage) (map[string]any, error) {
	if len(raw) == 0 || string(raw) == "null" {
		raw = json.RawMessage("{}")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	var args map[string]any
	if err := decoder.Decode(&args); err != nil {
		return nil, fmt.Errorf("arguments: %w", err)
	}
	return args, nil
}

func str(args map[string]any, key string) string {
	s, _ := args[key].(string)
	return s
}
