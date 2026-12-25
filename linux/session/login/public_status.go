package login

import "strings"

func publicRows(out map[string]any) []map[string]any {
	var rows []map[string]any
	switch list := out["accounts"].(type) {
	case []map[string]any:
		rows = list
	case []any:
		for _, item := range list {
			if row, ok := item.(map[string]any); ok {
				rows = append(rows, row)
			}
		}
	}
	return rows
}

func publicString(row map[string]any, keys ...string) string {
	for _, key := range keys {
		if s, ok := row[key].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

// PublicChannel reports whether a login channel belongs in the public
// workbench. Only PC Manager is exposed; unknown or hidden channels are not.
func PublicChannel(id, name string) bool {
	_ = name
	return strings.EqualFold(strings.TrimSpace(id), "pcmgr")
}

// publicStatusClass maps backend status spellings to one public vocabulary.
// Unknown or missing values stay unknown so they can never imply "valid".
func publicStatusClass(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "expired", "stale", "sign-in expired", "需重新登录":
		return "expired"
	case "session_only":
		return "session_only"
	case "revoked":
		return "revoked"
	case "offline", "离线":
		return "offline"
	case "alive", "online", "valid", "confirmed", "在线":
		return "valid"
	default:
		return "unknown"
	}
}

var publicStatusTopFields = map[string]bool{
	"ok": true, "state": true, "valid": true, "expired": true,
	"online": true, "checked_online": true,
	"identity": true, "selected_account": true,
	"nickname": true, "avatar": true, "openid": true,
	"provider": true, "provider_name": true,
	"expiry": true, "expires_at": true, "expires_in": true, "wxapp_expiry": true,
	"accounts": true, "login_service": true, "diagnostic": true, "diagnostics": true,
	"deleted": true, "error": true, "hint": true, "status": true,
	"schema_version": true, "revision": true, "complete": true, "current_id": true,
	"workspace_id": true, "change": true,
}

var publicServiceFields = map[string]bool{
	"running": true, "healthy": true, "url": true,
	"version": true, "protocol": true, "error": true,
}

var publicDiagnosticFields = map[string]bool{
	"code": true, "message": true, "relogin_required": true,
}

var publicDiagnosticsFields = map[string]bool{
	"account_file_exists": true, "account_schema": true, "account_state": true,
	"has_access_token": true, "has_refresh_token": true,
	"has_login_buffer": true, "has_launch_buffer": true,
	"expires_in": true, "expires_at_missing": true,
}

func copyPublicMap(src map[string]any, fields map[string]bool) map[string]any {
	out := make(map[string]any, len(fields))
	for key := range fields {
		if value, ok := src[key]; ok {
			out[key] = value
		}
	}
	return out
}

func publicUnavailable(message, code string) map[string]any {
	if message == "" {
		message = "账号状态不可用"
	}
	if code == "" {
		code = "unavailable"
	}
	out := map[string]any{
		"ok": false, "state": "unknown", "valid": false, "expired": false, "online": false,
		"checked_online": false, "accounts": []any{},
		"error": message, "diagnostic": map[string]any{"code": code, "message": message},
	}
	projectPublicAccounts(out)
	return out
}

// projectPublicAccounts normalizes an account status response: only PC
// Manager rows survive, rows are deduplicated, conflicts are resolved from a
// single current marker, and the whole response is reduced to an allowlist so
// backend maps, local paths and raw records cannot pass through to the UI.
func projectPublicAccounts(out map[string]any) {
	diag, _ := out["diagnostic"].(map[string]any)
	code := publicString(diag, "code")
	failed := out["ok"] == false || publicString(out, "error") != "" || (code != "" && !strings.EqualFold(code, "ok"))
	switch out["accounts"].(type) {
	case []any, []map[string]any:
	default:
		failed = true
	}

	rows := []any{}
	if !failed {
		seen := map[string]int{}
		currentMarks := 0
		orphanCurrent := false
		for _, src := range publicRows(out) {
			id := publicString(src, "id", "identity", "openid")
			provider := strings.ToLower(strings.TrimSpace(publicString(src, "provider")))
			if provider == "" && strings.HasPrefix(strings.ToLower(id), "pcmgr:") {
				provider = "pcmgr"
			}
			if provider != "pcmgr" {
				// Hidden or unsupported channels are ignored entirely, even if
				// they claim to be current; they must not create conflicts.
				continue
			}
			invalidID := false
			if id == "" {
				invalidID = true
			} else if prefix, suffix, scoped := strings.Cut(id, ":"); scoped && (!strings.EqualFold(prefix, "pcmgr") || strings.TrimSpace(suffix) == "") {
				invalidID = true
			}
			if invalidID {
				if src["current"] == true {
					orphanCurrent = true
				}
				continue
			}
			row := map[string]any{
				"id": id, "identity": id, "provider": "pcmgr", "provider_name": "电脑管家",
				"openid": publicString(src, "openid"), "nickname": publicString(src, "nickname", "nickName", "alias"),
				"avatar": publicString(src, "avatar"), "status": strings.ToLower(publicString(src, "statusEn", "status")),
				"current": src["current"] == true, "online": src["online"] == true,
			}
			for _, key := range []string{"expiry", "expires_at", "last_checked_at"} {
				switch src[key].(type) {
				case int, int64, float64, string:
					row[key] = src[key]
				}
			}
			if state := publicString(src, "check_status"); state != "" {
				row["check_status"] = publicCheckState(state)
			}
			if code := publicString(src, "check_error"); code != "" {
				row["check_error"] = publicErrorCode(code)
			}
			if row["current"] == true {
				currentMarks++
			}
			if i, exists := seen[id]; exists {
				if row["current"] == true && rows[i].(map[string]any)["current"] != true {
					rows[i] = row
				}
				continue
			}
			seen[id] = len(rows)
			rows = append(rows, row)
		}
		if currentMarks > 1 || orphanCurrent {
			for _, item := range rows {
				row := item.(map[string]any)
				row["current"] = false
			}
		}
	}

	for key := range out {
		if !publicStatusTopFields[key] {
			delete(out, key)
		}
	}
	if service, ok := out["login_service"].(map[string]any); ok {
		out["login_service"] = copyPublicMap(service, publicServiceFields)
	} else {
		delete(out, "login_service")
	}
	if diag, ok := out["diagnostic"].(map[string]any); ok {
		out["diagnostic"] = copyPublicMap(diag, publicDiagnosticFields)
	} else {
		delete(out, "diagnostic")
	}
	if diagnostics, ok := out["diagnostics"].(map[string]any); ok {
		out["diagnostics"] = copyPublicMap(diagnostics, publicDiagnosticsFields)
	} else {
		delete(out, "diagnostics")
	}

	out["accounts"], out["ok"] = rows, !failed
	summarizePublicStatus(out)
	if failed {
		out["state"], out["valid"], out["expired"], out["online"], out["checked_online"] = "unknown", false, false, false, false
		if publicString(out, "error") == "" {
			message := "账号状态不可用"
			if cleaned, ok := out["diagnostic"].(map[string]any); ok {
				if m := publicString(cleaned, "message"); m != "" {
					message = m
				}
			}
			out["error"] = message
		}
	}
	finalizePublicSnapshot(out, failed)
}

// summarizePublicStatus only handles fresh display rows, never account files.
func summarizePublicStatus(out map[string]any) {
	rows := publicRows(out)
	currentIdentity := publicString(out, "identity")
	sourceState := strings.ToLower(publicString(out, "state"))
	var current map[string]any
	conflict := false
	for _, row := range rows {
		if row["current"] != true {
			continue
		}
		id, _ := row["id"].(string)
		if strings.TrimSpace(id) == "" || current != nil {
			conflict = true
		}
		current = row
	}
	if conflict {
		current = nil
		for _, row := range rows {
			if row != nil {
				row["current"] = false
			}
		}
	}
	var currentID, currentRowIdentity string
	matches := false
	if current != nil {
		currentID, _ = current["id"].(string)
		currentRowIdentity, _ = current["identity"].(string)
		currentID = strings.TrimSpace(currentID)
		currentRowIdentity = strings.TrimSpace(currentRowIdentity)
		matches = currentIdentity != "" && (currentIdentity == currentID || (currentRowIdentity != "" && currentIdentity == currentRowIdentity))
	}
	checked, checkedOnline := false, false
	if current != nil && matches && out["checked_online"] == true {
		if value, ok := out["online"].(bool); ok {
			checked, checkedOnline = true, value
		}
	}

	state := "none"
	if current != nil {
		class := publicStatusClass(publicString(current, "status"))
		switch {
		case matches && (sourceState == "expired" || sourceState == "revoked"):
			state = sourceState
		case class == "expired" || class == "revoked":
			state = class
		case class == "session_only":
			state = "session_only"
		case checked:
			if checkedOnline {
				state = "valid"
			} else {
				state = "offline"
			}
		case class == "offline":
			state = "offline"
		case matches && sourceState == "offline":
			state = "offline"
		case class == "valid":
			state = "valid"
		default:
			state = "unknown"
		}
		if state == "valid" {
			if checked {
				current["online"] = checkedOnline
				current["status"] = "online"
			} else {
				current["online"] = current["online"] == true
			}
		} else {
			current["online"] = false
			if state == "offline" {
				current["status"] = "offline"
			} else if matches && (state == "expired" || state == "revoked" || state == "session_only") {
				current["status"] = state
			}
		}
	} else if len(rows) > 0 {
		state = "unconfirmed"
	}

	for _, key := range []string{"nickname", "avatar", "openid", "provider", "provider_name"} {
		if s, ok := current[key].(string); ok {
			out[key] = s
		} else {
			out[key] = ""
		}
	}
	id, _ := current["id"].(string)
	out["identity"], out["selected_account"] = strings.TrimSpace(id), strings.TrimSpace(id)
	out["expiry"] = current["expiry"]
	out["expires_at"] = 0
	if expiry := current["expires_at"]; expiry != nil {
		out["expires_at"] = expiry
	}
	out["state"], out["valid"] = state, state == "valid"
	out["expired"] = state == "expired" || state == "revoked"
	out["online"] = state == "valid" && current["online"] == true
}
