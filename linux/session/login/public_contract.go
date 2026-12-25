package login

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	PublicSchemaVersion   = 1
	AccountChangeOK       = "ok"
	AccountChangeConflict = "conflict"
	AccountChangeFailed   = "failed"
)

// PublicWorkspaceID turns a local workspace path into a stable opaque id so
// browser profile caches can be isolated without exposing the path itself.
func PublicWorkspaceID(seed string) string {
	seed = strings.TrimSpace(seed)
	if seed == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("wmpf-workspace-v1:" + seed))
	return "ws_" + hex.EncodeToString(sum[:8])
}

func publicIntString(value any) string {
	switch n := value.(type) {
	case int:
		return strconv.Itoa(n)
	case int64:
		return strconv.FormatInt(n, 10)
	case uint32:
		return strconv.FormatUint(uint64(n), 10)
	case uint64:
		return strconv.FormatUint(n, 10)
	case float64:
		if n == float64(int64(n)) {
			return strconv.FormatInt(int64(n), 10)
		}
		return strconv.FormatFloat(n, 'f', -1, 64)
	case json.Number:
		return n.String()
	case string:
		return strings.TrimSpace(n)
	}
	return ""
}

func publicBoolChar(value any) string {
	if value == true {
		return "1"
	}
	return "0"
}

func publicSnapshotRevision(out map[string]any) int64 {
	var b strings.Builder
	const sep = "\x1f"
	b.WriteString("v1")
	b.WriteString(sep)
	b.WriteString(publicString(out, "state"))
	b.WriteString(sep)
	b.WriteString(publicBoolChar(out["complete"]))
	b.WriteString(sep)
	b.WriteString(publicString(out, "current_id"))
	b.WriteString(sep)
	b.WriteString(publicString(out, "workspace_id"))
	b.WriteString(sep)
	diagCode := ""
	if diag, ok := out["diagnostic"].(map[string]any); ok {
		diagCode = publicString(diag, "code")
	}
	b.WriteString(diagCode)
	rows := append([]map[string]any(nil), publicRows(out)...)
	sort.SliceStable(rows, func(i, j int) bool {
		return publicString(rows[i], "id") < publicString(rows[j], "id")
	})
	for _, row := range rows {
		b.WriteString("\x1e")
		for _, value := range []string{
			publicString(row, "id"),
			publicString(row, "nickname"),
			publicString(row, "status"),
			publicBoolChar(row["current"]),
			publicBoolChar(row["online"]),
			publicIntString(row["last_checked_at"]),
			publicString(row, "check_status"),
			publicString(row, "check_error"),
		} {
			b.WriteString(value)
			b.WriteString(sep)
		}
	}
	hash := uint32(2166136261)
	for i := 0; i < len(b.String()); i++ {
		hash ^= uint32(b.String()[i])
		hash *= 16777619
	}
	return int64(hash)
}

func finalizePublicSnapshot(out map[string]any, failed bool) {
	diag, _ := out["diagnostic"].(map[string]any)
	code := publicString(diag, "code")
	message := publicString(diag, "message")
	relogin, _ := diag["relogin_required"].(bool)
	if failed && (code == "" || strings.EqualFold(code, "ok")) {
		code = "unavailable"
		if message == "" {
			message = "账号状态不可用"
		}
	}
	if code == "" {
		code = "ok"
	}
	out["diagnostic"] = map[string]any{"code": code, "message": message, "relogin_required": relogin}
	out["schema_version"] = PublicSchemaVersion
	out["complete"] = !failed
	id := publicString(out, "identity")
	out["current_id"] = id
	if _, ok := out["workspace_id"].(string); !ok {
		out["workspace_id"] = ""
	}
	out["revision"] = publicSnapshotRevision(out)
}

func clonePublicSnapshot(out map[string]any) map[string]any {
	if out == nil {
		return nil
	}
	clone := make(map[string]any, len(out))
	for key, value := range out {
		if key == "change" || key == "migration_report" {
			continue
		}
		clone[key] = value
	}
	if _, ok := out["accounts"]; ok {
		rows := make([]any, 0, len(publicRows(out)))
		for _, row := range publicRows(out) {
			copied := make(map[string]any, len(row))
			for key, value := range row {
				copied[key] = value
			}
			rows = append(rows, copied)
		}
		clone["accounts"] = rows
	}
	if diag, ok := out["diagnostic"].(map[string]any); ok {
		clone["diagnostic"] = copyPublicMap(diag, publicDiagnosticFields)
	}
	if diagnostics, ok := out["diagnostics"].(map[string]any); ok {
		clone["diagnostics"] = copyPublicMap(diagnostics, publicDiagnosticsFields)
	}
	if service, ok := out["login_service"].(map[string]any); ok {
		clone["login_service"] = copyPublicMap(service, publicServiceFields)
	}
	return clone
}

func publicSnapshotComplete(out map[string]any) bool {
	if out == nil || out["ok"] == false || out["complete"] == false || publicString(out, "error") != "" {
		return false
	}
	if diag, ok := out["diagnostic"].(map[string]any); ok {
		if code := publicString(diag, "code"); code != "" && !strings.EqualFold(code, "ok") {
			return false
		}
	}
	return true
}

func publicSnapshotRevisionOf(out map[string]any) int64 {
	if out == nil {
		return 0
	}
	if value, ok := out["revision"]; ok {
		if parsed, err := strconv.ParseInt(publicIntString(value), 10, 64); err == nil {
			return parsed
		}
	}
	return 0
}

func publicSnapshotCurrentID(out map[string]any) string {
	if out == nil {
		return ""
	}
	if id := publicString(out, "current_id"); id != "" {
		return id
	}
	return publicString(out, "identity", "selected_account")
}

// AccountChangeResult describes whether an action is visible in a read-back
// snapshot. Action success alone is never treated as a visible state change.
type AccountChangeResult struct {
	SchemaVersion int            `json:"schema_version"`
	Status        string         `json:"status"`
	OK            bool           `json:"ok"`
	Changed       bool           `json:"changed"`
	Reason        string         `json:"reason,omitempty"`
	Revision      int64          `json:"revision"`
	CurrentID     string         `json:"current_id"`
	Snapshot      map[string]any `json:"snapshot,omitempty"`
}

func newAccountChangeResult(status, reason string, changed bool, after map[string]any) AccountChangeResult {
	result := AccountChangeResult{
		SchemaVersion: PublicSchemaVersion, Status: status, OK: status == AccountChangeOK,
		Changed: changed, Reason: reason,
	}
	if after != nil {
		result.Revision = publicSnapshotRevisionOf(after)
		result.CurrentID = publicSnapshotCurrentID(after)
		result.Snapshot = clonePublicSnapshot(after)
	}
	return result
}

func AccountSelectChangeResult(before, after map[string]any, requested string) AccountChangeResult {
	if !publicSnapshotComplete(after) {
		return newAccountChangeResult(AccountChangeFailed, "readback_unavailable", false, after)
	}
	requested = strings.TrimSpace(requested)
	if requested == "" {
		return newAccountChangeResult(AccountChangeConflict, "missing_target", false, after)
	}
	matched, current := false, false
	matchedID := ""
	for _, row := range publicRows(after) {
		if publicString(row, "id") == requested || publicString(row, "openid") == requested || publicString(row, "identity") == requested {
			matched = true
			matchedID = publicString(row, "id")
			if row["current"] == true {
				current = true
			}
		}
	}
	currentID := publicSnapshotCurrentID(after)
	if !matched || !current || currentID == "" || currentID != matchedID {
		return newAccountChangeResult(AccountChangeConflict, "selection_not_reflected", false, after)
	}
	changed := before == nil || publicSnapshotCurrentID(before) != currentID || publicSnapshotRevisionOf(before) != publicSnapshotRevisionOf(after)
	return newAccountChangeResult(AccountChangeOK, "", changed, after)
}

func snapshotContainsAccount(snapshot map[string]any, requested string) bool {
	if snapshot == nil || strings.TrimSpace(requested) == "" {
		return false
	}
	for _, row := range publicRows(snapshot) {
		if publicString(row, "id") == requested || publicString(row, "openid") == requested || publicString(row, "identity") == requested {
			return true
		}
	}
	return false
}

func AccountDeleteChangeResult(before, after map[string]any, requested string) AccountChangeResult {
	if !publicSnapshotComplete(after) {
		return newAccountChangeResult(AccountChangeFailed, "readback_unavailable", false, after)
	}
	requested = strings.TrimSpace(requested)
	if requested == "" {
		return newAccountChangeResult(AccountChangeConflict, "missing_target", false, after)
	}
	if snapshotContainsAccount(after, requested) {
		return newAccountChangeResult(AccountChangeConflict, "deleted_account_still_visible", false, after)
	}
	changed := snapshotContainsAccount(before, requested) ||
		(before != nil && (publicSnapshotCurrentID(before) != publicSnapshotCurrentID(after) || publicSnapshotRevisionOf(before) != publicSnapshotRevisionOf(after)))
	return newAccountChangeResult(AccountChangeOK, "", changed, after)
}

func AccountLoginChangeResult(before, after map[string]any, identity string) AccountChangeResult {
	if !publicSnapshotComplete(after) {
		return newAccountChangeResult(AccountChangeFailed, "readback_unavailable", false, after)
	}
	identity = strings.TrimSpace(identity)
	currentID := publicSnapshotCurrentID(after)
	if currentID == "" {
		return newAccountChangeResult(AccountChangeConflict, "login_not_visible", false, after)
	}
	if identity != "" {
		found := currentID == identity
		for _, row := range publicRows(after) {
			if row["current"] != true {
				continue
			}
			if publicString(row, "id") == identity || publicString(row, "openid") == identity || publicString(row, "identity") == identity {
				found = true
			}
		}
		if !found {
			return newAccountChangeResult(AccountChangeConflict, "login_not_visible", false, after)
		}
	}
	changed := before == nil || publicSnapshotCurrentID(before) != currentID || publicSnapshotRevisionOf(before) != publicSnapshotRevisionOf(after)
	return newAccountChangeResult(AccountChangeOK, "", changed, after)
}

func AccountFailureChangeResult(reason string, after map[string]any) AccountChangeResult {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "failed"
	}
	return newAccountChangeResult(AccountChangeFailed, reason, false, after)
}

// AccountCheckView is a single account's check result. IDs and error
// categories only; never raw backend errors or another account's display.
type AccountCheckView struct {
	ID        string `json:"id"`
	CheckedAt int64  `json:"checked_at"`
	State     string `json:"state"`
	ErrorCode string `json:"error_code,omitempty"`
}

func publicCheckState(state string) string {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "valid", "online":
		return "valid"
	case "offline":
		return "offline"
	case "expired", "stale", "session_only":
		return "expired"
	case "revoked":
		return "revoked"
	default:
		return "unknown"
	}
}

func publicErrorCode(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return ""
	}
	if strings.ContainsAny(value, "/\\: ") {
		return "error"
	}
	var b strings.Builder
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.' {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if out == "" {
		return "error"
	}
	if len(out) > 64 {
		out = out[:64]
	}
	return out
}

// CurrentAccountCheck builds a check view for the current public account
// from a completed status snapshot.
func CurrentAccountCheck(out map[string]any, checkedAt int64, errorCode string) (AccountCheckView, bool) {
	id := publicSnapshotCurrentID(out)
	if id == "" {
		return AccountCheckView{}, false
	}
	state := strings.ToLower(publicString(out, "state"))
	if state == "valid" && out["online"] != true {
		state = "offline"
	}
	check := AccountCheckView{ID: id, CheckedAt: checkedAt, State: publicCheckState(state), ErrorCode: publicErrorCode(errorCode)}
	return check, true
}

// ApplyAccountCheck updates only the matching account row. An older check
// result (checked_at before the stored timestamp) is ignored, and other
// accounts, the current selection and the overall state stay untouched.
func ApplyAccountCheck(out map[string]any, check AccountCheckView) bool {
	if out == nil {
		return false
	}
	check.ID = strings.TrimSpace(check.ID)
	if check.ID == "" {
		return false
	}
	var target map[string]any
	for _, row := range publicRows(out) {
		if publicString(row, "id") == check.ID {
			target = row
			break
		}
	}
	if target == nil {
		return false
	}
	existing, _ := strconv.ParseInt(publicIntString(target["last_checked_at"]), 10, 64)
	if check.CheckedAt > 0 && existing > check.CheckedAt {
		return false
	}
	if check.CheckedAt > 0 {
		target["last_checked_at"] = check.CheckedAt
	}
	target["check_status"] = publicCheckState(check.State)
	target["check_error"] = publicErrorCode(check.ErrorCode)
	failed := out["complete"] == false || out["ok"] == false
	if _, ok := out["diagnostic"]; !ok {
		failed = false
	}
	finalizePublicSnapshot(out, failed)
	return true
}

// AccountChanged is the small public event payload. It carries no account
// rows; consumers re-read a complete snapshot when the revision differs.
type AccountChanged struct {
	SchemaVersion int    `json:"schema_version"`
	Revision      int64  `json:"revision"`
	Reason        string `json:"reason"`
	CurrentID     string `json:"current_id,omitempty"`
	Complete      bool   `json:"complete"`
	At            int64  `json:"at,omitempty"`
}

type AccountEventHub struct {
	mu          sync.Mutex
	next        int
	subscribers map[int]chan AccountChanged
	last        AccountChanged
}

func NewAccountEventHub() *AccountEventHub {
	return &AccountEventHub{subscribers: map[int]chan AccountChanged{}}
}

func publicEventReason(reason string) string {
	reason = strings.ToLower(strings.TrimSpace(reason))
	if reason == "" {
		return "changed"
	}
	var b strings.Builder
	for _, r := range reason {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if out == "" {
		return "changed"
	}
	if len(out) > 32 {
		out = out[:32]
	}
	return out
}

func (h *AccountEventHub) Publish(snapshot map[string]any, reason string) AccountChanged {
	event := AccountChanged{
		SchemaVersion: PublicSchemaVersion,
		Revision:      publicSnapshotRevisionOf(snapshot),
		Reason:        publicEventReason(reason),
		CurrentID:     publicSnapshotCurrentID(snapshot),
		Complete:      snapshot != nil && snapshot["complete"] != false,
		At:            time.Now().Unix(),
	}
	if h == nil {
		return event
	}
	h.mu.Lock()
	h.last = event
	for _, ch := range h.subscribers {
		select {
		case ch <- event:
		default:
			// Lost events are recoverable by re-reading the snapshot.
		}
	}
	h.mu.Unlock()
	return event
}

func (h *AccountEventHub) Subscribe() (<-chan AccountChanged, func()) {
	ch := make(chan AccountChanged, 8)
	if h == nil {
		return ch, func() {}
	}
	h.mu.Lock()
	if h.subscribers == nil {
		h.subscribers = map[int]chan AccountChanged{}
	}
	id := h.next
	h.next++
	h.subscribers[id] = ch
	h.mu.Unlock()
	cancel := func() {
		h.mu.Lock()
		if existing, ok := h.subscribers[id]; ok {
			delete(h.subscribers, id)
			close(existing)
		}
		h.mu.Unlock()
	}
	return ch, cancel
}

func (h *AccountEventHub) Latest() AccountChanged {
	if h == nil {
		return AccountChanged{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.last
}

// AccountEventNeedsRefresh reports whether an event should trigger a full
// snapshot read. Duplicate events for the current revision are ignored; stale
// or out-of-order events still trigger a read of current truth.
func AccountEventNeedsRefresh(current map[string]any, event AccountChanged) bool {
	if current == nil || current["complete"] == false {
		return true
	}
	return publicSnapshotRevisionOf(current) != event.Revision
}

// AccountMigrationRecord is a synthetic migration input row. It deliberately
// has no raw token/session fields: the report contract only counts outcomes.
type AccountMigrationRecord struct {
	Source   string
	ID       string
	Provider string
	State    string
	Current  bool
	Invalid  bool
}

type MigrationReport struct {
	SchemaVersion int  `json:"schema_version"`
	Read          int  `json:"read"`
	Unique        int  `json:"unique"`
	Duplicate     int  `json:"duplicate"`
	Conflict      int  `json:"conflict"`
	Skipped       int  `json:"skipped"`
	Failed        int  `json:"failed"`
	Writes        int  `json:"writes"`
	DryRun        bool `json:"dry_run"`
}

// AnalyzeAccountMigration classifies synthetic records without writing,
// logging or returning sensitive raw fields. It is deterministic and can be
// re-run safely; because Writes is always zero there is nothing to roll back.
func AnalyzeAccountMigration(records []AccountMigrationRecord) MigrationReport {
	report := MigrationReport{SchemaVersion: PublicSchemaVersion, DryRun: true}
	seen := map[string]AccountMigrationRecord{}
	for _, record := range records {
		report.Read++
		provider := strings.ToLower(strings.TrimSpace(record.Provider))
		id := strings.TrimSpace(record.ID)
		if record.Invalid {
			report.Failed++
			continue
		}
		if provider == "" {
			if strings.HasPrefix(strings.ToLower(id), "pcmgr:") {
				provider = "pcmgr"
			}
		}
		if provider != "pcmgr" {
			report.Skipped++
			continue
		}
		if id == "" || (strings.Contains(id, ":") && (!strings.HasPrefix(strings.ToLower(id), "pcmgr:") || strings.TrimSpace(id[strings.Index(id, ":")+1:]) == "")) {
			report.Failed++
			continue
		}
		previous, exists := seen[id]
		if exists {
			if previous.Current != record.Current || strings.TrimSpace(previous.State) != strings.TrimSpace(record.State) {
				report.Conflict++
			} else {
				report.Duplicate++
			}
			continue
		}
		seen[id] = record
		report.Unique++
	}
	return report
}
