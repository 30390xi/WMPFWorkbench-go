package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"sort"
	"strings"
	"time"
)

// serveDiagnosticsZip exports a redacted diagnostic bundle as a ZIP archive.
// It contains configuration, environment, tool state and the operation log —
// no QR images, access keys, MCP tokens or login credentials. The archive is
// built in memory so no temporary files are left on disk.
func (d *desktop) serveDiagnosticsZip(w http.ResponseWriter, r *http.Request) {
	buf := &bytes.Buffer{}
	zw := zip.NewWriter(buf)
	now := time.Now()
	generated := now.Format(time.RFC3339)

	writeText := func(name, content string) {
		f, err := zw.Create(name)
		if err != nil {
			return
		}
		_, _ = f.Write([]byte(content))
	}
	writeJSON := func(name string, value any) {
		raw, err := json.MarshalIndent(value, "", "  ")
		if err != nil {
			return
		}
		writeText(name, string(raw)+"\n")
	}

	writeText("README.txt", strings.Join([]string{
		"WMPF 小程序工作台 · Linux 诊断包",
		"生成时间: " + generated,
		"",
		"本包由工作台本地生成，仅包含脱敏后的配置、环境、工具状态与运行日志。",
		"不包含二维码、访问密钥、MCP token、CDP token 或登录凭据。",
		"请确认内容后再对外分享。",
		"",
		"文件说明:",
		"  environment.json  运行环境与目录（路径已保留，密钥字段已脱敏）",
		"  service.json      当前监听与端口配置（只读）",
		"  status.json       工作台进程健康状态",
		"  tools.json        工具名称、开关状态与用途",
		"  log.jsonl         本次进程运行日志（已脱敏）",
	}, "\n"))

	redactor := &zipRedactor{secrets: []string{d.uiKey, d.mcpKey, d.cdpToken}}
	writeJSON("environment.json", redactor.value(d.environment()))
	writeJSON("service.json", redactor.value(d.serviceConfig()))
	writeJSON("status.json", redactor.value(d.serviceStatus()))

	d.mu.Lock()
	tools := make([]map[string]any, 0, len(d.tools))
	for _, t := range d.tools {
		tools = append(tools, map[string]any{
			"name":        t.Name,
			"description": redactor.text(t.Description),
			"enabled":     !containsString(d.disabled, t.Name) && d.mcpOn,
		})
	}
	logs := append([]operation(nil), d.log...)
	d.mu.Unlock()
	sort.Slice(tools, func(i, j int) bool {
		return fmt.Sprint(tools[i]["name"]) < fmt.Sprint(tools[j]["name"])
	})
	writeJSON("tools.json", tools)

	var logBuf bytes.Buffer
	for _, op := range logs {
		line, err := json.Marshal(map[string]any{
			"time":    op.Time.Format(time.RFC3339),
			"source":  op.Source,
			"tool":    op.Tool,
			"result":  op.Result,
			"message": redactor.text(op.Message),
			"ms":      op.Millis,
		})
		if err == nil {
			logBuf.Write(line)
			logBuf.WriteByte('\n')
		}
	}
	writeText("log.jsonl", logBuf.String())

	d.record("GUI", "diagnostics-zip", "ok", "已导出脱敏诊断 ZIP")

	if err := zw.Close(); err != nil {
		http.Error(w, "failed to build diagnostics archive", http.StatusInternalServerError)
		return
	}
	filename := fmt.Sprintf("wmpf-diagnostics-%s.zip", now.Format("20060102-150405"))
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", "attachment; filename="+path.Base(filename))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", fmt.Sprint(buf.Len()))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func containsString(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

// zipRedactor masks secret-bearing fields and the concrete access-key values
// anywhere they appear in the bundle, including inside operation messages.
type zipRedactor struct {
	secrets []string
}

func (r *zipRedactor) text(text string) string {
	text = maskLogText(text, nil)
	for _, secret := range r.secrets {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "***")
		}
	}
	return text
}

func (r *zipRedactor) value(value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			if secretKey(key) {
				out[key] = "***"
			} else {
				out[key] = r.value(item)
			}
		}
		return out
	case map[string]string:
		out := make(map[string]string, len(v))
		for key, item := range v {
			if secretKey(key) {
				out[key] = "***"
			} else {
				out[key] = r.text(item)
			}
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = r.value(item)
		}
		return out
	case []string:
		out := make([]string, len(v))
		for i, item := range v {
			out[i] = r.text(item)
		}
		return out
	case string:
		return r.text(v)
	default:
		return value
	}
}

func secretKey(key string) bool {
	k := strings.ToLower(key)
	for _, part := range []string{"key", "token", "secret", "password", "passwd", "credential", "authorization", "cookie", "auth"} {
		if strings.Contains(k, part) {
			return true
		}
	}
	return false
}
