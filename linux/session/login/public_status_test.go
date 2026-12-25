package login

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPublicAccountProjection(t *testing.T) {
	input := map[string]any{"identity": "pcmgr:B", "nickName": "B", "current": true, "online": true, "extra": "private"}
	out := map[string]any{"accounts": []any{map[string]any{"id": "pcmgr:B"}, input,
		map[string]any{"id": "gameassist:A", "current": true}, map[string]any{"id": "appstore:B"}}, "selected_account": "pcmgr:old"}
	projectPublicAccounts(out)
	rows := out["accounts"].([]any)
	if len(rows) != 1 || out["identity"] != "pcmgr:B" || out["nickname"] != "B" || rows[0].(map[string]any)["extra"] != nil {
		t.Fatal("expected one sanitized current account")
	}
	out["diagnostic"] = map[string]any{"code": "unavailable"}
	projectPublicAccounts(out)
	if out["ok"] != false || out["state"] != "unknown" || out["identity"] != "" || len(out["accounts"].([]any)) != 0 {
		t.Fatal("failed query retained previous data")
	}
}

func TestPublicStatusContract(t *testing.T) {
	for _, tc := range []struct {
		name, status, state, id string
		first, second, online   bool
	}{
		{"selected", "alive", "valid", "pcmgr:B", false, true, true},
		{"expired", "expired", "expired", "pcmgr:B", false, true, false},
		{"offline", "offline", "offline", "pcmgr:B", false, true, false},
		{"conflict", "alive", "unconfirmed", "", true, true, false},
		{"missing", "alive", "unconfirmed", "", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, typed := range []bool{false, true} {
				a := map[string]any{"id": "pcmgr:A", "current": tc.first}
				b := map[string]any{"id": "pcmgr:B", "current": tc.second, "status": tc.status, "online": true}
				out := map[string]any{"accounts": []any{a, b}, "selected_account": "pcmgr:A", "nickname": "old"}
				if typed {
					out["accounts"] = []map[string]any{a, b}
				}
				summarizePublicStatus(out)
				if out["identity"] != tc.id || out["selected_account"] != tc.id || out["state"] != tc.state || out["online"] != tc.online || out["nickname"] != "" {
					t.Fatalf("invalid summary: %v", out)
				}
				if tc.id == "" && (a["current"] == true || b["current"] == true) {
					t.Fatal("ambiguous selection still marked current")
				}
			}
		})
	}
}

func TestPublicStatusUnknownAndConflicts(t *testing.T) {
	row := func(id string, current bool, status string, online bool) map[string]any {
		return map[string]any{"id": id, "provider": "pcmgr", "current": current, "status": status, "online": online}
	}
	for _, tc := range []struct {
		name, state string
		accounts    []any
		identity    string
	}{
		{"empty", "none", []any{}, ""},
		{"unknown status", "unknown", []any{row("pcmgr:A", true, "mystery", true)}, "pcmgr:A"},
		{"missing status", "unknown", []any{row("pcmgr:A", true, "", true)}, "pcmgr:A"},
		{"same id duplicate current", "unconfirmed", []any{row("pcmgr:A", true, "alive", true), row("pcmgr:A", true, "alive", true)}, ""},
		{"different id current", "unconfirmed", []any{row("pcmgr:A", true, "alive", true), row("pcmgr:B", true, "alive", true)}, ""},
		{"missing id current", "unconfirmed", []any{row("pcmgr:A", false, "alive", true), row("", true, "alive", true)}, ""},
		{"hidden current ignored", "valid", []any{row("pcmgr:A", true, "alive", true), map[string]any{"id": "gameassist:G", "provider": "gameassist", "current": true, "status": "alive", "online": true}}, "pcmgr:A"},
		{"expired beats online", "expired", []any{row("pcmgr:A", true, "expired", true)}, "pcmgr:A"},
		{"revoked beats online", "revoked", []any{row("pcmgr:A", true, "revoked", true)}, "pcmgr:A"},
		{"sidecar stale spelling", "expired", []any{row("pcmgr:A", true, "sign-in expired", false)}, "pcmgr:A"},
		{"offline beats online flag", "offline", []any{row("pcmgr:A", true, "offline", true)}, "pcmgr:A"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := map[string]any{"accounts": tc.accounts, "state": "valid", "nickname": "old"}
			projectPublicAccounts(out)
			if out["state"] != tc.state || out["identity"] != tc.identity || out["selected_account"] != tc.identity {
				t.Fatalf("state=%v identity=%v want state=%s id=%q (%v)", out["state"], out["identity"], tc.state, tc.identity, out)
			}
			if tc.state == "valid" {
				if out["valid"] != true {
					t.Fatalf("expected valid summary: %v", out)
				}
			} else if out["valid"] != false || out["online"] != false {
				t.Fatalf("non-valid state kept valid/online: %v", out)
			}
			if tc.name == "unknown status" || tc.name == "missing status" || tc.name == "expired beats online" || tc.name == "revoked beats online" || tc.name == "offline beats online flag" {
				for _, item := range out["accounts"].([]any) {
					r := item.(map[string]any)
					if r["online"] != false {
						t.Fatalf("row still reports online: %v", r)
					}
				}
			}
			if tc.state == "unconfirmed" {
				for _, item := range out["accounts"].([]any) {
					if item.(map[string]any)["current"] == true {
						t.Fatalf("conflicting current marker survived: %v", out)
					}
				}
			}
		})
	}
}

func TestPublicCheckedOnlineOverlay(t *testing.T) {
	base := func(identity string, checked bool, online bool, row map[string]any) map[string]any {
		out := map[string]any{"accounts": []any{row}, "identity": identity, "checked_online": checked, "online": online}
		if checked {
			out["state"] = "valid"
		}
		return out
	}
	alive := func() map[string]any {
		return map[string]any{"id": "pcmgr:A", "provider": "pcmgr", "current": true, "status": "alive", "online": true}
	}
	checkedOffline := base("pcmgr:A", true, false, alive())
	summarizePublicStatus(checkedOffline)
	if checkedOffline["state"] != "offline" || checkedOffline["online"] != false || checkedOffline["valid"] != false {
		t.Fatalf("fresh offline check ignored: %v", checkedOffline)
	}
	checkedOnline := base("pcmgr:A", true, true, map[string]any{"id": "pcmgr:A", "provider": "pcmgr", "current": true, "status": "", "online": false})
	summarizePublicStatus(checkedOnline)
	if checkedOnline["state"] != "valid" || checkedOnline["online"] != true {
		t.Fatalf("fresh online check did not confirm validity: %v", checkedOnline)
	}
	mismatch := base("pcmgr:B", true, false, alive())
	summarizePublicStatus(mismatch)
	if mismatch["state"] != "valid" || mismatch["online"] != true {
		t.Fatalf("check for another account changed the current one: %v", mismatch)
	}
	expired := base("pcmgr:A", true, true, map[string]any{"id": "pcmgr:A", "provider": "pcmgr", "current": true, "status": "expired", "online": true})
	summarizePublicStatus(expired)
	if expired["state"] != "expired" || expired["online"] != false {
		t.Fatalf("expired state must win over online flag: %v", expired)
	}
	sourceExpired := base("pcmgr:A", false, false, alive())
	sourceExpired["state"] = "expired"
	summarizePublicStatus(sourceExpired)
	if sourceExpired["state"] != "expired" || sourceExpired["expired"] != true {
		t.Fatalf("matched source expiry ignored: %v", sourceExpired)
	}
}

func TestPublicResponseAllowlist(t *testing.T) {
	const marker = "LEAK_MARKER"
	out := map[string]any{
		"ok": true, "state": "valid", "extra_private": marker, "creds_path": "/secret/" + marker,
		"warnings": []string{marker},
		"accounts": []any{map[string]any{
			"id": "pcmgr:A", "provider": "pcmgr", "current": true, "status": "alive", "online": true,
			"nickname": "A", "avatar": "", "openid": "open-a", "extra": marker, "creds_path": marker,
		}},
		"login_service": map[string]any{"running": true, "healthy": true, "url": "http://127.0.0.1:8788", "binary": marker, "workspace": marker, "error": ""},
		"diagnostic":    map[string]any{"code": "ok", "message": "ok", "detail": marker, "error": marker},
		"diagnostics": map[string]any{
			"remote_home": "/secret/" + marker, "account_file": "/secret/" + marker, "account_file_exists": true,
			"account_schema": 2, "account_state": "online", "has_access_token": true, "extra": marker,
		},
	}
	projectPublicAccounts(out)
	raw, _ := json.Marshal(out)
	if strings.Contains(string(raw), marker) {
		t.Fatalf("disallowed field leaked: %s", raw)
	}
	service, _ := out["login_service"].(map[string]any)
	if service["url"] != "http://127.0.0.1:8788" || service["running"] != true {
		t.Fatalf("allowed service fields lost: %v", service)
	}
	diag, _ := out["diagnostics"].(map[string]any)
	if diag["account_file_exists"] != true || diag["account_schema"] != 2 {
		t.Fatalf("allowed diagnostics lost: %v", diag)
	}
	row := out["accounts"].([]any)[0].(map[string]any)
	if row["nickname"] != "A" || row["id"] != "pcmgr:A" {
		t.Fatalf("allowed row fields lost: %v", row)
	}
	if row["extra"] != nil {
		t.Fatalf("row passthrough leaked: %v", row)
	}
}

func TestPublicUnavailableAndChannels(t *testing.T) {
	out := publicUnavailable("账号查询服务不可用", "unavailable")
	if out["ok"] != false || out["state"] != "unknown" || out["valid"] != false || out["online"] != false ||
		out["error"] != "账号查询服务不可用" || len(out["accounts"].([]any)) != 0 {
		t.Fatalf("bad unavailable response: %v", out)
	}
	diag, _ := out["diagnostic"].(map[string]any)
	if diag["code"] != "unavailable" {
		t.Fatalf("missing diagnostic: %v", out)
	}
	if !PublicChannel("pcmgr", "电脑管家") || !PublicChannel(" PCMGR ", "") ||
		PublicChannel("appstore", "应用宝") || PublicChannel("gameassist", "手游助手") ||
		PublicChannel("qqbrowser", "QQ浏览器") || PublicChannel("unknown", "") {
		t.Fatal("public channel allowlist is not pcmgr-only")
	}
}
