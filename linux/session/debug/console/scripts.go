package console

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"wmpf-lab/bridge/cdp"
	"wmpf-lab/session/debug/cdpkit"
)

// Scripts lists the scripts the bridge's Debugger.scriptParsed index holds, or
// pages one script's source through Debugger.getScriptSource. With neither
// script_id nor url it lists the first 300 rows; otherwise it returns
// max_bytes (1–40000) characters from offset and the next offset to read.
//
// Port of WMPFWorkbench-go native/internal/core/service.go scripts (cdp_scripts)
// (Apache-2.0). Unchanged except for taking the connection as a parameter.
func Scripts(ctx context.Context, conn *cdp.Session, args map[string]any) (map[string]any, error) {
	if conn == nil {
		return cdpkit.NotConnected(), nil
	}
	id, uri := cdpkit.Str(args, "script_id"), cdpkit.Str(args, "url")
	rows := conn.Buffer.Scripts()
	if id == "" && uri == "" {
		items := []any{}
		for _, r := range rows[:min(len(rows), 300)] {
			items = append(items, map[string]any{"scriptId": r["scriptId"], "url": r["url"], "length": r["length"]})
		}
		return map[string]any{"ok": true, "count": len(rows), "index": conn.Buffer.ScriptStatus(), "items": items}, nil
	}
	offset, limit := cdpkit.Integer(args, "offset"), cdpkit.Integer(args, "max_bytes")
	if offset < 0 || limit < 1 || limit > 40000 {
		return nil, errors.New("offset 应 ≥ 0，max_bytes 应为 1–40000")
	}
	if id == "" {
		for _, r := range rows {
			if r["url"] == uri {
				id = fmt.Sprint(r["scriptId"])
				break
			}
		}
	}
	if id == "" {
		return nil, errors.New("找不到该 URL 的脚本")
	}
	raw, err := conn.Send(ctx, "Debugger.getScriptSource", map[string]any{"scriptId": id}, "")
	if err != nil {
		return nil, err
	}
	var response map[string]any
	json.Unmarshal(raw, &response)
	text, _ := response["scriptSource"].(string)
	chars := []rune(text)
	end := min(offset+limit, len(chars))
	start := min(offset, len(chars))
	var next any
	if end < len(chars) {
		next = end
	}
	return map[string]any{"ok": true, "bytes": len(chars), "total_bytes": len(chars), "offset": offset, "returned_bytes": end - start, "truncated": end < len(chars), "next_offset": next, "scriptSource": string(chars[start:end])}, nil
}
