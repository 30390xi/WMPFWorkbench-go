package scan

import (
	"bytes"
	"cmp"
	"encoding/json"
	"html/template"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// Report is the outcome of one scan. scan-report.json and scan-report.html
// hold all of it; a tool response holds at most maxFindingsInResponse findings.
type Report struct {
	Generated        string         `json:"generated"`
	Target           string         `json:"target"`
	AppID            string         `json:"appid,omitempty"`
	Version          string         `json:"version,omitempty"`
	FilesScanned     int            `json:"files_scanned"`
	Count            int            `json:"count"`
	BySeverity       map[string]int `json:"by_severity"`
	ByRule           []RuleCount    `json:"by_rule"`
	Findings         []Finding      `json:"findings"`
	FindingsReturned int            `json:"findings_returned"`
	Truncated        bool           `json:"truncated"`
	Report           string         `json:"report"`
	ReportJSON       string         `json:"report_json"`
}

// RuleCount is how often one rule hit.
type RuleCount struct {
	RuleID   string `json:"rule_id"`
	Rule     string `json:"rule"`
	Severity string `json:"severity"`
	Count    int    `json:"count"`
}

const maxFindingsInResponse = 200

// writeReport records a scan as JSON and as HTML and returns it.
func (s *Service) writeReport(root, appid, version string, findings []Finding, files int) (*Report, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	report := &Report{
		Generated: time.Now().Format("2006-01-02 15:04:05"), Target: root, AppID: appid, Version: version,
		FilesScanned: files, Count: len(findings), BySeverity: map[string]int{}, ByRule: []RuleCount{},
		Findings: findings, FindingsReturned: len(findings),
		Report: s.reportPath(), ReportJSON: s.reportJSON(),
	}
	counts := map[string]*RuleCount{}
	for _, f := range findings {
		report.BySeverity[f.Severity]++
		if counts[f.RuleID] == nil {
			counts[f.RuleID] = &RuleCount{RuleID: f.RuleID, Rule: f.Rule, Severity: f.Severity}
		}
		counts[f.RuleID].Count++
	}
	for _, count := range counts {
		report.ByRule = append(report.ByRule, *count)
	}
	slices.SortFunc(report.ByRule, func(a, b RuleCount) int {
		if ra, rb := severityRank(a.Severity), severityRank(b.Severity); ra != rb {
			return ra - rb
		}
		if a.Count != b.Count {
			return b.Count - a.Count
		}
		return cmp.Compare(a.RuleID, b.RuleID)
	})
	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return nil, err
	}
	page, err := renderHTML(report)
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(report.Report, page); err != nil {
		return nil, err
	}
	if err := writeFileAtomic(report.ReportJSON, raw); err != nil {
		return nil, err
	}
	return report, nil
}

// response is the report as a tool returns it: the JSON report with its
// findings capped, or with html set, the HTML report's path and size.
func (r *Report) response(html bool) any {
	if html {
		var size int64
		if st, err := os.Stat(r.Report); err == nil {
			size = st.Size()
		}
		return map[string]any{
			"report": r.Report, "exists": true, "size": size, "report_json": r.ReportJSON,
			"generated": r.Generated, "target": r.Target, "appid": r.AppID, "version": r.Version,
			"files_scanned": r.FilesScanned, "count": r.Count, "by_severity": r.BySeverity,
		}
	}
	capped := *r
	capped.Findings = r.Findings[:min(len(r.Findings), maxFindingsInResponse)]
	capped.FindingsReturned = len(capped.Findings)
	capped.Truncated = len(r.Findings) > len(capped.Findings)
	return &capped
}

func writeFileAtomic(path string, raw []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(raw)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

type reportRow struct {
	Finding
	SeverityText string
}

type pageData struct {
	*Report
	Rows         []reportRow
	High, Medium int
	LowInfo      int
}

// reportTemplate is the report page of the reference workbench.
const reportTemplate = `<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>敏感信息扫描报告</title>
<style>
:root{--bg:#f6f8f7;--panel:#fff;--text:#1f2933;--muted:#6b7280;--border:#dfe5e2;--head:#eef5f1;--accent:#16a34a;--high:#dc2626;--medium:#d97706;--low:#2563eb;--info:#6b7280}
@media(prefers-color-scheme:dark){:root{--bg:#1b1d21;--panel:#26292d;--text:#e5e7eb;--muted:#9ca3af;--border:#3a3e45;--head:#2e3136;--accent:#4ade80;--high:#f87171;--medium:#fbbf24;--low:#60a5fa;--info:#9ca3af}}
*{box-sizing:border-box}body{margin:0;background:var(--bg);color:var(--text);font:13px/1.55 "Microsoft YaHei UI",system-ui,sans-serif}
.wrap{max-width:1180px;margin:0 auto;padding:28px 22px 40px}
h1{font-size:24px;margin:0 0 4px}.sub{color:var(--muted);margin:0 0 20px}
.summary{display:grid;grid-template-columns:repeat(5,minmax(0,1fr));gap:10px;margin-bottom:16px}
.metric{background:var(--panel);border:1px solid var(--border);border-radius:9px;padding:12px}.metric .k{font-size:11px;color:var(--muted)}.metric .v{font-size:22px;font-weight:700;margin-top:3px}
.target{background:var(--panel);border:1px solid var(--border);border-radius:9px;padding:12px 14px;margin-bottom:16px}.target div{color:var(--muted);font-size:12px;margin:2px 0}.target code{color:var(--text)}
.toolbar{display:flex;gap:8px;align-items:center;margin:0 0 10px}.toolbar input{flex:1;max-width:340px;background:var(--panel);color:var(--text);border:1px solid var(--border);border-radius:7px;padding:8px 10px}
table{width:100%;border-collapse:collapse;background:var(--panel);border:1px solid var(--border);border-radius:9px;overflow:hidden}
th,td{padding:9px 10px;border-bottom:1px solid var(--border);text-align:left;vertical-align:top}th{background:var(--head);font-size:11px;color:var(--muted);font-weight:600}
tr:last-child td{border-bottom:0}.sev{font-weight:700}.sev.high{color:var(--high)}.sev.medium{color:var(--medium)}.sev.low{color:var(--low)}.sev.info{color:var(--info)}
.file{max-width:280px;word-break:break-all}.line{white-space:nowrap;color:var(--muted)}
code{display:block;max-width:520px;white-space:pre-wrap;word-break:break-all;background:var(--head);border-radius:5px;padding:5px 7px;font-family:Consolas,monospace;font-size:11px}
button{border:1px solid var(--border);background:var(--panel);color:var(--text);border-radius:6px;padding:4px 8px;cursor:pointer}
.empty{padding:30px;text-align:center;color:var(--muted)}
</style></head><body><div class="wrap">
{{if eq .Target "."}}<h1>工程个人信息检查</h1><p class="sub">生成于 {{.Generated}} · 仅记录位置，未保存原文。请核对格式匹配结果。</p>{{else}}<h1>敏感信息扫描报告</h1><p class="sub">wmpf-lab · 生成于 {{.Generated}} · 密钥已脱敏</p>{{end}}
<div class="summary"><div class="metric"><div class="k">扫描文件</div><div class="v">{{.FilesScanned}}</div></div><div class="metric"><div class="k">命中总数</div><div class="v">{{.Count}}</div></div><div class="metric"><div class="k">高危</div><div class="v sev high">{{.High}}</div></div><div class="metric"><div class="k">中危</div><div class="v sev medium">{{.Medium}}</div></div><div class="metric"><div class="k">低危/提示</div><div class="v">{{.LowInfo}}</div></div></div>
{{if ne .Target "."}}
<div class="target"><div>目标 AppID：<code>{{if .AppID}}{{.AppID}}{{else}}未知{{end}}</code></div><div>版本：<code>{{if .Version}}{{.Version}}{{else}}未知{{end}}</code></div><div>扫描目录：<code>{{.Target}}</code></div></div>
{{end}}
<div class="toolbar"><input id="filter" placeholder="按规则或文件筛选"><span class="sub" style="margin:0">共 {{.Count}} 条</span></div>
{{if .Findings}}<table id="findings"><thead><tr><th>等级</th><th>规则</th><th>文件</th><th>位置</th>{{if ne .Target "."}}<th>代码上下文（已脱敏）/ 匹配内容</th>{{end}}</tr></thead><tbody>
{{range .Rows}}<tr><td><span class="sev {{.Severity}}">{{.SeverityText}}</span></td><td title="{{.RuleID}}">{{.Rule}}</td><td class="file" title="{{.File}}">{{.FileDisplay}}</td><td class="line">{{.Line}}:{{.Column}}</td>{{if ne $.Target "."}}<td><code>{{.Snippet}}</code><div style="margin-top:5px"><button data-copy="{{.Match}}">复制匹配内容（已脱敏）</button></div></td>{{end}}</tr>{{end}}
</tbody></table>{{else}}<div class="empty">没有发现匹配项。</div>{{end}}
</div><script>
document.getElementById('filter').addEventListener('input',function(e){var q=e.target.value.toLowerCase();document.querySelectorAll('#findings tbody tr').forEach(function(tr){tr.style.display=tr.textContent.toLowerCase().indexOf(q)>=0?'':'none';});});
document.querySelectorAll('[data-copy]').forEach(function(b){b.addEventListener('click',function(){navigator.clipboard.writeText(b.dataset.copy);});});
</script></body></html>`

var reportTmpl = template.Must(template.New("report").Parse(reportTemplate))

func renderHTML(report *Report) ([]byte, error) {
	texts := map[string]string{"high": "高危", "medium": "中危", "low": "低危", "info": "提示"}
	rows := make([]reportRow, 0, len(report.Findings))
	for _, f := range report.Findings {
		text := texts[f.Severity]
		if text == "" {
			text = f.Severity
		}
		rows = append(rows, reportRow{f, text})
	}
	data := pageData{Report: report, Rows: rows, High: report.BySeverity["high"], Medium: report.BySeverity["medium"], LowInfo: report.BySeverity["low"] + report.BySeverity["info"]}
	var page bytes.Buffer
	if err := reportTmpl.Execute(&page, data); err != nil {
		return nil, err
	}
	return page.Bytes(), nil
}
