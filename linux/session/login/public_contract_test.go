package login

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func syntheticSnapshot(t *testing.T, workspace string, accounts ...map[string]any) map[string]any {
	t.Helper()
	out := map[string]any{"accounts": []any{}, "workspace_id": workspace}
	for _, account := range accounts {
		out["accounts"] = append(out["accounts"].([]any), account)
	}
	projectPublicAccounts(out)
	return out
}

func TestPublicSnapshotContract(t *testing.T) {
	workspace := PublicWorkspaceID("C:/workspace/one")
	if workspace == "" || strings.Contains(workspace, "workspace") || PublicWorkspaceID("C:/workspace/two") == workspace || PublicWorkspaceID("C:/workspace/one") != workspace {
		t.Fatalf("workspace id is not stable/opaque: %q", workspace)
	}
	a := map[string]any{"id": "pcmgr:A", "provider": "pcmgr", "current": true, "status": "alive", "online": true, "nickname": "A", "last_checked_at": 10}
	first := syntheticSnapshot(t, workspace, a)
	if first["schema_version"] != PublicSchemaVersion || first["complete"] != true || first["state"] != "valid" ||
		first["current_id"] != "pcmgr:A" || first["revision"].(int64) == 0 || first["workspace_id"] != workspace {
		t.Fatalf("bad snapshot: %v", first)
	}
	firstRevision := first["revision"].(int64)
	again := syntheticSnapshot(t, workspace, map[string]any{"id": "pcmgr:A", "provider": "pcmgr", "current": true, "status": "alive", "online": true, "nickname": "A", "last_checked_at": 10})
	if again["revision"] != firstRevision {
		t.Fatalf("revision not deterministic: %v vs %v", again["revision"], firstRevision)
	}
	renamed := syntheticSnapshot(t, workspace, map[string]any{"id": "pcmgr:A", "provider": "pcmgr", "current": true, "status": "alive", "online": true, "nickname": "A2", "last_checked_at": 10})
	if renamed["revision"] == firstRevision {
		t.Fatal("revision did not change after snapshot content changed")
	}
	failed := publicUnavailable("账号状态不可用", "unavailable")
	if failed["complete"] != false || failed["current_id"] != "" || failed["state"] != "unknown" ||
		failed["schema_version"] != PublicSchemaVersion || failed["revision"].(int64) == 0 {
		t.Fatalf("bad failed snapshot: %v", failed)
	}
	diag := failed["diagnostic"].(map[string]any)
	if diag["code"] != "unavailable" || diag["message"] == "" || diag["relogin_required"] != false {
		t.Fatalf("bad diagnostic: %v", diag)
	}
}

func TestSnapshotRevisionMatchesSharedFixture(t *testing.T) {
	first := syntheticSnapshot(t, "ws_test", map[string]any{
		"id": "pcmgr:A", "provider": "pcmgr", "current": true, "status": "alive", "online": true,
		"nickname": "A", "last_checked_at": 10,
	})
	first["diagnostic"] = map[string]any{"code": "ok"}
	var err error
	raw, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	// The fixture hashes to the same value in account-view.js.
	if got := syntheticSnapshot(t, "ws_test", map[string]any{
		"id": "pcmgr:A", "provider": "pcmgr", "current": true, "status": "alive", "online": true,
		"nickname": "A", "last_checked_at": 10,
	}); got["revision"] != int64(1241264654) {
		t.Fatalf("first revision = %v, want 1241264654", got["revision"])
	}
	second := syntheticSnapshot(t, "ws_test",
		map[string]any{"id": "pcmgr:B", "provider": "pcmgr", "current": true, "status": "alive", "online": true, "nickname": "B", "last_checked_at": 20},
		map[string]any{"id": "pcmgr:A", "provider": "pcmgr", "status": "expired", "online": false, "nickname": "A", "last_checked_at": 10},
	)
	if second["revision"] != int64(1987364111) {
		t.Fatalf("second revision = %v, want 1987364111", second["revision"])
	}
}

func TestAccountChangeResults(t *testing.T) {
	before := syntheticSnapshot(t, "ws", map[string]any{"id": "pcmgr:A", "provider": "pcmgr", "current": true, "status": "alive", "online": true})
	after := syntheticSnapshot(t, "ws", map[string]any{"id": "pcmgr:A", "provider": "pcmgr", "status": "alive", "online": true}, map[string]any{"id": "pcmgr:B", "provider": "pcmgr", "current": true, "status": "alive", "online": true})
	ok := AccountSelectChangeResult(before, after, "pcmgr:B")
	if ok.Status != AccountChangeOK || !ok.OK || !ok.Changed || ok.Revision != publicSnapshotRevisionOf(after) || ok.CurrentID != "pcmgr:B" || ok.Snapshot == nil {
		t.Fatalf("select ok = %+v", ok)
	}
	conflict := AccountSelectChangeResult(before, after, "pcmgr:A")
	if conflict.Status != AccountChangeConflict || conflict.OK || conflict.Changed || conflict.Reason != "selection_not_reflected" {
		t.Fatalf("select conflict = %+v", conflict)
	}
	failed := AccountSelectChangeResult(before, publicUnavailable("账号状态不可用", "unavailable"), "pcmgr:B")
	if failed.Status != AccountChangeFailed || failed.OK || failed.Reason != "readback_unavailable" || failed.Snapshot == nil {
		t.Fatalf("select failed = %+v", failed)
	}
	// Attaching the result to the response must remarshal without recursion.
	after["change"] = ok
	if _, err := json.Marshal(after); err != nil {
		t.Fatalf("change result snapshot recursed: %v", err)
	}

	removed := syntheticSnapshot(t, "ws", map[string]any{"id": "pcmgr:A", "provider": "pcmgr", "current": true, "status": "alive", "online": true})
	delOK := AccountDeleteChangeResult(after, removed, "pcmgr:B")
	if delOK.Status != AccountChangeOK || !delOK.OK || !delOK.Changed {
		t.Fatalf("delete ok = %+v", delOK)
	}
	delConflict := AccountDeleteChangeResult(after, removed, "pcmgr:A")
	if delConflict.Status != AccountChangeConflict || delConflict.Reason != "deleted_account_still_visible" {
		t.Fatalf("delete conflict = %+v", delConflict)
	}
	loginOK := AccountLoginChangeResult(before, after, "pcmgr:B")
	if loginOK.Status != AccountChangeOK || !loginOK.OK || !loginOK.Changed {
		t.Fatalf("login ok = %+v", loginOK)
	}
	unconfirmed := syntheticSnapshot(t, "ws", map[string]any{"id": "pcmgr:B", "provider": "pcmgr", "status": "alive", "online": true})
	loginConflict := AccountLoginChangeResult(before, unconfirmed, "pcmgr:B")
	if loginConflict.Status != AccountChangeConflict || loginConflict.Reason != "login_not_visible" {
		t.Fatalf("login conflict = %+v", loginConflict)
	}
	if got := AccountFailureChangeResult("backend_error", nil); got.Status != AccountChangeFailed || got.Reason != "backend_error" {
		t.Fatalf("failure result = %+v", got)
	}
}

func TestAccountCheckViewIsolatedAndOrdered(t *testing.T) {
	snapshot := syntheticSnapshot(t, "ws",
		map[string]any{"id": "pcmgr:A", "provider": "pcmgr", "current": true, "status": "alive", "online": true},
		map[string]any{"id": "pcmgr:B", "provider": "pcmgr", "status": "alive", "online": true},
	)
	initialRevision := snapshot["revision"].(int64)
	if !ApplyAccountCheck(snapshot, AccountCheckView{ID: "pcmgr:A", CheckedAt: 100, State: "valid"}) {
		t.Fatal("check A was not applied")
	}
	rowA, rowB := snapshot["accounts"].([]any)[0].(map[string]any), snapshot["accounts"].([]any)[1].(map[string]any)
	if rowA["last_checked_at"] != int64(100) || rowA["check_status"] != "valid" || snapshot["revision"] == initialRevision {
		t.Fatalf("check A not reflected: %v", snapshot)
	}
	if rowB["last_checked_at"] != nil || rowB["check_status"] != nil || snapshot["current_id"] != "pcmgr:A" {
		t.Fatalf("check A changed B/current: %v", snapshot)
	}
	afterA := snapshot["revision"].(int64)
	if ApplyAccountCheck(snapshot, AccountCheckView{ID: "pcmgr:A", CheckedAt: 50, State: "offline", ErrorCode: "timeout"}) {
		t.Fatal("late older check A overwrote newer result")
	}
	if snapshot["revision"] != afterA || rowA["check_status"] != "valid" {
		t.Fatalf("late check changed snapshot: %v", snapshot)
	}
	beforeB := snapshot["revision"].(int64)
	if !ApplyAccountCheck(snapshot, AccountCheckView{ID: "pcmgr:B", CheckedAt: 120, State: "offline", ErrorCode: "ual_credentials_expired"}) {
		t.Fatal("check B was not applied")
	}
	if rowB["check_status"] != "offline" || rowB["check_error"] != "ual_credentials_expired" || rowA["check_status"] != "valid" {
		t.Fatalf("check B isolation failed: %v", snapshot)
	}
	if snapshot["state"] != "valid" || snapshot["online"] != true || snapshot["current_id"] != "pcmgr:A" || snapshot["revision"] == beforeB {
		t.Fatalf("check B changed current summary: %v", snapshot)
	}
	if ApplyAccountCheck(snapshot, AccountCheckView{ID: "pcmgr:missing", CheckedAt: 130, State: "valid"}) {
		t.Fatal("check for missing account was applied")
	}
	if snapshot["accounts"].([]any)[1].(map[string]any)["check_error"] != "ual_credentials_expired" {
		t.Fatal("other account row was modified")
	}
}

func TestAccountChangedContract(t *testing.T) {
	hub := NewAccountEventHub()
	ch, cancel := hub.Subscribe()
	defer cancel()
	before := syntheticSnapshot(t, "ws", map[string]any{"id": "pcmgr:A", "provider": "pcmgr", "current": true, "status": "alive", "online": true})
	event := hub.Publish(before, "Select Account!")
	if event.SchemaVersion != PublicSchemaVersion || event.Revision != publicSnapshotRevisionOf(before) ||
		event.Reason != "selectaccount" || event.CurrentID != "pcmgr:A" || !event.Complete {
		t.Fatalf("bad event: %+v", event)
	}
	select {
	case got := <-ch:
		if got.Revision != event.Revision || got.Reason != event.Reason {
			t.Fatalf("delivered event = %+v", got)
		}
	default:
		t.Fatal("subscriber received no event")
	}
	if hub.Latest().Revision != event.Revision {
		t.Fatalf("latest = %+v", hub.Latest())
	}
	if AccountEventNeedsRefresh(before, event) {
		t.Fatal("duplicate event should not refresh the same snapshot revision")
	}
	next := syntheticSnapshot(t, "ws", map[string]any{"id": "pcmgr:A", "provider": "pcmgr", "current": true, "status": "alive", "online": true, "nickname": "changed"})
	staleEvent := AccountChanged{SchemaVersion: PublicSchemaVersion, Revision: publicSnapshotRevisionOf(before), Reason: "poll"}
	if !AccountEventNeedsRefresh(next, staleEvent) {
		t.Fatal("stale/out-of-order event must re-read current truth")
	}
	if !AccountEventNeedsRefresh(publicUnavailable("x", "unavailable"), event) || !AccountEventNeedsRefresh(nil, event) {
		t.Fatal("incomplete snapshot must refresh on any event")
	}
	// A slow subscriber must not block publishers; dropped events are recoverable.
	slow, stopSlow := hub.Subscribe()
	_ = slow
	defer stopSlow()
	for i := 0; i < 20; i++ {
		hub.Publish(next, "poll")
	}
	if hub.Latest().Revision != publicSnapshotRevisionOf(next) {
		t.Fatal("latest event lost after dropped notifications")
	}
}

func TestMigrationReportContract(t *testing.T) {
	records := []AccountMigrationRecord{
		{Source: "active", ID: "pcmgr:A", Provider: "pcmgr", State: "alive", Current: true},
		{Source: "copy", ID: "pcmgr:A", Provider: "pcmgr", State: "alive", Current: true},
		{Source: "conflict", ID: "pcmgr:A", Provider: "pcmgr", State: "expired", Current: false},
		{Source: "hidden", ID: "gameassist:G", Provider: "gameassist", State: "alive"},
		{Source: "missing-id", ID: "", Provider: "pcmgr"},
		{Source: "bad-json", ID: "pcmgr:B", Provider: "pcmgr", Invalid: true},
		{Source: "second", ID: "pcmgr:C", Provider: "pcmgr", State: "alive", Current: false},
	}
	before := append([]AccountMigrationRecord(nil), records...)
	report := AnalyzeAccountMigration(records)
	if report.SchemaVersion != PublicSchemaVersion || !report.DryRun || report.Writes != 0 {
		t.Fatalf("report defaults = %+v", report)
	}
	if report.Read != 7 || report.Unique != 2 || report.Duplicate != 1 || report.Conflict != 1 ||
		report.Skipped != 1 || report.Failed != 2 || report.Unique+report.Duplicate+report.Conflict+report.Skipped+report.Failed != report.Read {
		t.Fatalf("report counts = %+v", report)
	}
	if again := AnalyzeAccountMigration(records); !reflect.DeepEqual(report, again) {
		t.Fatalf("report not idempotent: %+v vs %+v", report, again)
	}
	if !reflect.DeepEqual(records, before) {
		t.Fatal("report mutated its input (rollback impossible)")
	}
	raw, _ := json.Marshal(report)
	for _, marker := range []string{"pcmgr:A", "bad-json", "active", "gameassist"} {
		if strings.Contains(string(raw), marker) {
			t.Fatalf("report leaked source details: %s", raw)
		}
	}
}
