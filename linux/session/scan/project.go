package scan

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"wmpf-lab/session/toolkit"
)

// RegisterProject binds the local privacy report to one operator-selected tree.
// Neither the active applet nor a tool argument can change that root.
func RegisterProject(add toolkit.Adder, project, work string, checkSession toolkit.ProjectCheck) error {
	abs, err := filepath.Abs(project)
	if err != nil {
		return err
	}
	root, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return err
	}
	info, err := os.Stat(root)
	if err != nil {
		return err
	}
	if !info.IsDir() || filepath.Dir(root) == root {
		return errors.New("-project requires a project directory")
	}
	state := filepath.Join(work, "privacy", fmt.Sprintf("%x", sha256.Sum256([]byte(root))))
	s, err := New(Config{StateDir: state})
	if err != nil {
		return err
	}
	if err := s.migrateProjectRules(); err != nil {
		return err
	}
	p := projectScan{Service: s, root: root, checkSession: checkSession}
	add.Add(toolkit.Tool{Name: "scan.rules", Description: "管理本工程的脱敏检查规则。add 需要 pattern，update 和 remove 用 id 或唯一名称定位。按 id 更新时可用 name 改名。",
		Schema: `{"type":"object","properties":{"action":{"type":"string","enum":["list","add","update","remove"]},"id":{"type":"string"},"name":{"type":"string"},"pattern":{"type":"string"},"severity":{"type":"string"},"enabled":{"type":"boolean"}},"additionalProperties":false}`, Call: s.rules})
	add.Add(toolkit.Tool{Name: "scan.run", Description: "使用工程规则检查 -project 指定的目录，只记录位置和类别。可传 session_id 核对活动小程序和工程 AppID。",
		Schema: `{"type":"object","properties":{"path":{"type":"string","description":"省略或填写启动时指定的工程目录"},"session_id":{"type":"string","minLength":1}},"additionalProperties":false}`, Call: p.run})
	add.Add(toolkit.Tool{Name: "scan.report", Description: "读取本工程最近的脱敏报告或返回本地 HTML 路径。",
		Schema: `{"type":"object","properties":{"format":{"type":"string","enum":["json","html"]}},"additionalProperties":false}`, Call: p.latest})
	return nil
}

type projectScan struct {
	*Service
	root         string
	checkSession toolkit.ProjectCheck
}

// Earlier project settings stored only disabled IDs, or null for none.
func (s *Service) migrateProjectRules() error {
	data, err := os.ReadFile(s.rulesPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var disabled []string
	if json.Unmarshal(data, &disabled) != nil || disabled != nil && len(disabled) == 0 {
		return nil // A full rule list, including a deliberately empty list.
	}
	rules := slices.Clone(s.defaults)
	for i := range rules {
		rules[i].Enabled = !slices.Contains(disabled, rules[i].ID)
	}
	return s.writeRules(rules)
}

func projectArgs(raw json.RawMessage, args any) error {
	if len(raw) == 0 {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(args)
}

func (p *projectScan) run(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		Path    string          `json:"path"`
		Session json.RawMessage `json:"session_id"`
	}
	if err := projectArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.Path != "" && filepath.Clean(args.Path) != p.root {
		return nil, errors.New("path must match -project")
	}
	p.mu.Lock()
	rules, err := p.readRules()
	p.mu.Unlock()
	if err != nil {
		return nil, err
	}
	var active []compiled
	redact := make([]compiled, 0, len(rules)+len(p.defaults))
	for _, rule := range rules {
		re, err := regexp.Compile(rule.Pattern)
		if err != nil {
			return nil, fmt.Errorf("invalid rule %s: %w", rule.ID, err)
		}
		redact = append(redact, compiled{rule, re})
		if rule.Enabled {
			active = append(active, redact[len(redact)-1])
		}
	}
	// Keep personal data out of file names even if its rule was edited or removed.
	for _, rule := range p.defaults {
		if !slices.ContainsFunc(rules, func(r Rule) bool { return r.Pattern == rule.Pattern }) {
			redact = append(redact, compiled{rule, regexp.MustCompile(rule.Pattern)})
		}
	}
	if len(active) == 0 {
		return nil, errors.New("没有启用的个人信息检查规则")
	}
	root, err := os.OpenRoot(p.root)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err := p.checkSession.Verify(ctx, root, args.Session); err != nil {
		return nil, err
	}
	files := 0
	findings := []Finding{}
	err = fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() {
			if skipDirs[entry.Name()] || filepath.Join(p.root, path) == filepath.Dir(p.dir) {
				return fs.SkipDir
			}
			return nil
		}
		if !entry.Type().IsRegular() || binaryExt[strings.ToLower(filepath.Ext(path))] {
			return nil
		}
		st, err := entry.Info()
		if err != nil || st.Size() > maxScanFile {
			return err
		}
		data, err := root.ReadFile(filepath.FromSlash(path))
		if err != nil || bytes.IndexByte(data, 0) >= 0 {
			return err
		}
		files++
		for _, rule := range redact {
			if rule.re.MatchString(path) {
				path = "[已隐藏]"
				break
			}
		}
		line := 0
		for text := range bytes.Lines(data) {
			line++
			for _, c := range active {
				for _, loc := range c.re.FindAllIndex(text, 10001-len(findings)) {
					if loc[0] == loc[1] {
						continue
					}
					if len(findings) >= 10000 {
						return errors.New("命中超过 10000 条，请指定更小的工程目录")
					}
					findings = append(findings, Finding{RuleID: c.rule.ID, Rule: c.rule.Name, Severity: c.rule.Severity,
						File: path, FileDisplay: path, Line: line, Column: loc[0] + 1, SourceType: "project"})
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	report, err := p.writeReport(".", "", "", findings, files)
	if err != nil {
		return nil, err
	}
	return report.response(false), nil
}

func (p *projectScan) latest(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		Format string `json:"format"`
	}
	if err := projectArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.Format != "" && args.Format != "html" && args.Format != "json" {
		return nil, errors.New("format must be json or html")
	}
	res, err := p.report(ctx, raw)
	if report, ok := res.(*Report); ok {
		return report.response(false), nil
	}
	return res, err
}
