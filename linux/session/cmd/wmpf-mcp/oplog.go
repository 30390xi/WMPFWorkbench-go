package main

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const maxLogEntries = 400

var (
	logOpenID     = regexp.MustCompile(`\bow[A-Za-z0-9_-]{10,}\b`)
	logBearer     = regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._-]+`)
	logTokenValue = regexp.MustCompile(`(?i)("?(?:access_token|refresh_token|login_token|session_key|pass_ticket|ticket)"?\s*[:=]\s*"?)([A-Za-z0-9._-]{8,})`)
	logAppID      = regexp.MustCompile(`^wx[0-9a-zA-Z]{16}$`)
)

// summarizeOperation builds a short, human readable operation line without
// copying raw arguments or result payloads into the log. Errors are kept but
// masked so the user can see why an action failed.
func summarizeOperation(tool string, raw json.RawMessage, result any, err error, state string) string {
	args := decodeLogArgs(raw)
	res := asLogMap(result)
	if err != nil {
		detail := maskLogText(err.Error(), args)
		if detail == "" {
			detail = "未知错误"
		}
		return clipLogText(tool + " 失败：" + detail)
	}
	if state == "error" {
		reason := firstLogString(res, "reason", "error", "hint", "note")
		if reason == "" {
			reason = "工具返回失败状态"
		}
		return clipLogText(tool + " 失败：" + maskLogText(reason, args))
	}
	var message string
	switch tool {
	case "index":
		message = summarizeIndex(args, res)
	case "search_mini_programs":
		message = summarizeSearch(args, res)
	case "login_status":
		message = summarizeLoginStatus(res)
	case "login":
		message = summarizeLogin(args, res)
	case "get_app_detail":
		message = summarizeAppDetail(args, res)
	case "export_mini_program":
		message = summarizeExportStart(args, res)
	case "export_status":
		message = summarizeExportStatus(args, res)
	case "decrypt_wxapkg":
		message = summarizeDecrypt(args, res)
	case "extract_api_surface":
		message = fmt.Sprintf("提取静态接口面：请求地址 %d 个 · 云函数 %d 个 · 页面 %d 个",
			logInt(res, "request_urls_total"), logInt(res, "cloud_functions_total"), logInt(res, "pages_total"))
	case "package.resolve":
		message = fmt.Sprintf("查询本机小程序包：%d 个包 · %s", logInt(res, "package_count"), humanBytes(logInt(res, "total_bytes")))
	default:
		message = "调用 " + tool
	}
	if state == "cached" {
		message += "（缓存）"
	}
	return clipLogText(maskLogText(message, nil))
}

func decodeLogArgs(raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	return m
}

func asLogMap(value any) map[string]any {
	if m, ok := value.(map[string]any); ok {
		return m
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	return m
}

func logString(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if value, ok := m[key].(string); ok {
		return strings.TrimSpace(value)
	}
	return ""
}

func firstLogString(m map[string]any, keys ...string) string {
	for _, key := range keys {
		if value := logString(m, key); value != "" {
			return value
		}
	}
	return ""
}

func logInt(m map[string]any, key string) int {
	if m == nil {
		return 0
	}
	switch value := m[key].(type) {
	case float64:
		return int(value)
	case int:
		return value
	case int64:
		return int(value)
	case json.Number:
		n, _ := strconv.Atoi(value.String())
		return n
	}
	return 0
}

func logBool(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	value, _ := m[key].(bool)
	return value
}

func logListLen(m map[string]any, key string) int {
	if m == nil {
		return 0
	}
	value, ok := m[key]
	if !ok || value == nil {
		return 0
	}
	switch v := value.(type) {
	case []any:
		return len(v)
	case map[string]any:
		return len(v)
	case string:
		return 0
	}
	rv := reflect.ValueOf(value)
	switch rv.Kind() {
	case reflect.Slice, reflect.Array, reflect.Map:
		return rv.Len()
	}
	return 0
}

func whitelistArg(args map[string]any, key string, allowed ...string) string {
	value := strings.ToLower(logString(args, key))
	for _, item := range allowed {
		if value == item {
			return value
		}
	}
	return ""
}

func maskLogText(text string, args map[string]any) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	text = logOpenID.ReplaceAllStringFunc(text, func(match string) string { return match[:6] + "…" })
	text = logBearer.ReplaceAllString(text, "Bearer ***")
	text = logTokenValue.ReplaceAllString(text, "$1***")
	// Drop argument values that a tool echoed back in an error message.
	for _, value := range args {
		if s, ok := value.(string); ok && utf8.RuneCountInString(s) >= 3 {
			text = strings.ReplaceAll(text, s, "…")
		}
	}
	return text
}

func clipLogText(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	const limit = 240
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	runes := []rune(text)
	return string(runes[:limit-1]) + "…"
}

func humanBytes(n int) string {
	switch {
	case n >= 1024*1024:
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	case n >= 1024:
		return fmt.Sprintf("%d KB", n/1024)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func safeAppID(value string) string {
	value = strings.TrimSpace(value)
	if logAppID.MatchString(value) {
		return value
	}
	return ""
}

func summarizeIndex(args, res map[string]any) string {
	action := whitelistArg(args, "action", "stats", "browse", "rebuild", "packages")
	if action == "" {
		action = "stats"
	}
	switch action {
	case "browse":
		if appid := safeAppID(logString(args, "appid")); appid != "" {
			return "查看本机索引记录：" + appid
		}
		total := logInt(res, "total")
		if total == 0 {
			total = logListLen(res, "items")
		}
		return fmt.Sprintf("浏览本机索引：本页 %d 个 · 共 %d 个", logListLen(res, "items"), total)
	case "rebuild":
		return fmt.Sprintf("重建本机索引完成：%d 个小程序", logInt(res, "app_count"))
	case "packages":
		return fmt.Sprintf("列出本机包元数据：%d 个包", logListLen(res, "packages"))
	default:
		return fmt.Sprintf("读取本机索引：%d 个小程序", logInt(res, "app_count"))
	}
}

func summarizeSearch(args, res map[string]any) string {
	source := whitelistArg(args, "source", "auto", "yyb", "offline", "wechat", "online", "local")
	if source == "" {
		source = "auto"
	}
	label := map[string]string{"auto": "综合", "yyb": "应用宝", "online": "应用宝", "offline": "本机索引", "local": "本机索引", "wechat": "微信搜索"}[source]
	total := logInt(res, "total")
	if total == 0 {
		total = logListLen(res, "items")
	}
	message := fmt.Sprintf("搜索小程序（%s）：%d 条", label, total)
	if logBool(res, "cached") {
		message += " · 缓存"
	}
	if logBool(res, "truncated") {
		message += " · 结果已截断"
	}
	return message
}

func loginStateLabel(state string) string {
	switch strings.ToLower(state) {
	case "starting":
		return "正在生成二维码"
	case "pending", "waiting":
		return "等待微信扫码"
	case "scanned", "authorized":
		return "已扫码，等待手机确认"
	case "confirmed", "saved":
		return "登录成功，账号已保存"
	case "cancelled", "canceled":
		return "登录已取消"
	case "expired":
		return "二维码已过期"
	case "failed":
		return "登录失败"
	case "valid":
		return "本地有效"
	case "none", "":
		return "未登录"
	case "revoked":
		return "已失效"
	default:
		return state
	}
}

func channelLabel(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "appstore", "yyb":
		return "应用宝"
	case "pcmgr":
		return "电脑管家"
	case "":
		return ""
	default:
		return ""
	}
}

func summarizeLoginStatus(res map[string]any) string {
	state := logString(res, "state")
	message := "账号状态：" + loginStateLabel(state)
	if provider := channelLabel(logString(res, "provider")); provider != "" {
		message += "（" + provider + "）"
	}
	if logBool(res, "checked_online") && state != "" && state != "none" {
		if logBool(res, "online") {
			message += " · 在线"
		} else {
			message += " · 离线"
		}
	}
	if service, ok := res["login_service"].(map[string]any); ok {
		if running, _ := service["running"].(bool); running {
			version := logString(service, "version")
			if version != "" {
				message += " · 登录服务 " + version
			}
		} else {
			message += " · 登录服务未运行"
		}
	}
	return message
}

func summarizeLogin(args, res map[string]any) string {
	action := whitelistArg(args, "action", "start", "status", "cancel", "channels", "accounts", "keepalive", "select", "delete")
	if action == "" {
		if logString(args, "login_id") != "" {
			action = "status"
		} else {
			action = "start"
		}
	}
	state := logString(res, "state")
	switch action {
	case "start":
		channel := channelLabel(logString(res, "channel"))
		if channel == "" {
			channel = channelLabel(logString(args, "channel"))
		}
		message := "生成登录二维码"
		if channel != "" {
			message += "（" + channel + "）"
		}
		if state != "" && state != "pending" && state != "waiting" {
			message += "：" + loginStateLabel(state)
		} else {
			message += "，等待微信扫码"
		}
		return message
	case "status":
		return "登录状态：" + loginStateLabel(state)
	case "cancel":
		return "取消登录"
	case "channels":
		return fmt.Sprintf("读取登录渠道：%d 个可用", logListLen(res, "channels"))
	case "accounts":
		return fmt.Sprintf("读取已保存账号：%d 个", logListLen(res, "accounts"))
	case "keepalive":
		message := "检查当前账号"
		if logBool(res, "checked_online") || res["online"] != nil {
			if logBool(res, "online") {
				message += "：在线"
			} else {
				message += "：离线"
			}
		}
		return message
	case "select":
		return "切换当前账号"
	case "delete":
		return "删除本机账号"
	}
	return "登录操作：" + action
}

func summarizeAppDetail(args, res map[string]any) string {
	appid := safeAppID(logString(args, "appid"))
	name := firstLogString(res, "name", "app_name")
	if nested, ok := res["app"].(map[string]any); ok {
		if name == "" {
			name = firstLogString(nested, "name", "app_name")
		}
		if appid == "" {
			appid = safeAppID(logString(nested, "appid"))
		}
	}
	if name == "" && appid == "" {
		return "查询小程序详情"
	}
	if name == "" {
		name = appid
	}
	message := "查看小程序详情：" + name
	if appid != "" && appid != name {
		message += "（" + appid + "）"
	}
	if state := firstLogString(res, "listing_state", "state"); state != "" {
		message += " · " + state
	}
	return message
}

func summarizeExportStart(args, res map[string]any) string {
	target := safeAppID(logString(args, "appid"))
	if target == "" {
		target = safeAppID(logString(res, "appid"))
	}
	if nested, ok := res["result"].(map[string]any); ok && target == "" {
		target = safeAppID(logString(nested, "appid"))
	}
	if target == "" {
		target = "小程序包"
	}
	task := logString(res, "task_id")
	message := "提交导出任务：" + target
	if task != "" {
		message += " · " + task
	}
	if state := logString(res, "state"); state != "" {
		message += " · " + exportStateLabel(state)
	}
	return message
}

func exportStateLabel(state string) string {
	switch state {
	case "queued":
		return "排队中"
	case "running":
		return "进行中"
	case "done":
		return "已完成"
	case "failed":
		return "失败"
	case "cancelled":
		return "已取消"
	case "unknown":
		return "任务不存在"
	default:
		return state
	}
}

func summarizeExportStatus(args, res map[string]any) string {
	action := whitelistArg(args, "action", "status", "list", "cancel")
	if action == "" {
		action = "status"
	}
	if action == "list" {
		return fmt.Sprintf("查询导出任务列表：%d 个", logListLen(res, "tasks"))
	}
	task := logString(res, "task_id")
	if task == "" {
		task = logString(args, "task_id")
	}
	if task == "" {
		task = "最近任务"
	}
	state := exportStateLabel(logString(res, "state"))
	if action == "cancel" {
		if state == "" {
			state = "已取消"
		}
		return "取消导出任务 " + task + "：" + state
	}
	message := "查询导出任务 " + task + "：" + state
	if phase := logString(res, "phase"); phase != "" && logString(res, "state") != "done" {
		message += "（" + phase + "）"
	}
	if result, ok := res["result"].(map[string]any); ok {
		if packages := logListLen(result, "packages"); packages > 0 {
			message += fmt.Sprintf(" · %d 个包", packages)
		}
	}
	return message
}

func summarizeDecrypt(args, res map[string]any) string {
	action := whitelistArg(args, "action", "start", "status", "list", "cancel")
	if action == "" {
		action = "start"
	}
	if action == "list" {
		return fmt.Sprintf("查询解密任务列表：%d 个", logListLen(res, "tasks"))
	}
	task := logString(res, "task_id")
	if task == "" {
		task = logString(args, "task_id")
	}
	if task == "" {
		task = "最近任务"
	}
	if action == "cancel" {
		state := logString(res, "state")
		if state == "" {
			state = "cancelled"
		}
		return "取消解密任务 " + task + "：" + exportStateLabel(state)
	}
	if action == "status" {
		message := "查询解密任务 " + task + "：" + exportStateLabel(logString(res, "state"))
		if phase := logString(res, "phase"); phase != "" && logString(res, "state") != "done" {
			message += "（" + phase + "）"
		}
		return message
	}
	state := logString(res, "state")
	message := "提交离线解密任务"
	if target := safeAppID(logString(args, "appid")); target != "" {
		message += "：" + target
	}
	if task != "" {
		message += " · " + task
	}
	if state != "" {
		message += " · " + exportStateLabel(state)
	}
	return message
}
