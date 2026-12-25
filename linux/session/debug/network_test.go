package debug

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"wmpf-lab/session/debug/cdptest"
)

func newNetworkTestService(t *testing.T, responseBody string, base64Encoded bool) (*cdptest.Server, *Service) {
	t.Helper()
	server := cdptest.New(t)
	server.SetHandler(func(_ context.Context, method string, _ json.RawMessage) (any, error) {
		switch method {
		case "Network.getResponseBody":
			return map[string]any{"body": responseBody, "base64Encoded": base64Encoded}, nil
		case "Network.getRequestPostData":
			return map[string]any{"postData": "post-data-from-runtime"}, nil
		}
		return map[string]any{}, nil
	})
	conn := server.Dial(context.Background(), t)
	service := New(fakeSource{conn: conn, ws: server.URL, appID: testAppID})
	service.UseStateDir(t.TempDir())
	return server, service
}

func networkCall(t *testing.T, service *Service, args string) map[string]any {
	t.Helper()
	raw, err := json.Marshal(call(t, service, "network", args))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func networkNum(v any) float64 {
	n, _ := v.(float64)
	return n
}

func networkItems(t *testing.T, service *Service, args string) []map[string]any {
	t.Helper()
	result := networkCall(t, service, args)
	raw, _ := result["items"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		if row, ok := item.(map[string]any); ok {
			out = append(out, row)
		}
	}
	return out
}

func waitForNetworkRecord(t *testing.T, service *Service, requestID string, wantBody, wantReq bool) map[string]any {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for {
		for _, row := range networkItems(t, service, `{"action":"list","limit":20}`) {
			if row["request_id"] != requestID {
				continue
			}
			if wantBody && row["body_kind"] == nil && row["body_file"] == nil {
				continue
			}
			if wantReq && row["req_file"] == nil {
				continue
			}
			return row
		}
		if time.Now().After(deadline) {
			t.Fatalf("request %s was not persisted with wantBody=%v wantReq=%v", requestID, wantBody, wantReq)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestNetworkCapturesBinaryAndOversizedPayloads(t *testing.T) {
	// 100KB response starting with the PNG signature; base64Encoded=true forces
	// binary decoding and externalisation above the 64KB inline threshold.
	resp := make([]byte, 100000)
	copy(resp, []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a})
	copy(resp[40000:], []byte("PAYLOAD-MARKER-IN-BINARY"))
	for i := 1000; i < len(resp); i++ {
		if resp[i] == 0 {
			resp[i] = byte(i % 251)
		}
	}
	// 70KB binary request carrying the ELF magic through postDataEntries.
	req := make([]byte, 70000)
	copy(req, []byte{0x7f, 'E', 'L', 'F'})
	for i := 1000; i < len(req); i++ {
		if req[i] == 0 {
			req[i] = byte(i % 241)
		}
	}

	server, service := newNetworkTestService(t, base64.StdEncoding.EncodeToString(resp), true)
	// Any network call binds the event listener and enables the Network domain.
	cfg := networkCall(t, service, `{"action":"config"}`)
	if cfg["ok"] != true {
		t.Fatalf("config=%v", cfg)
	}
	list := networkCall(t, service, `{"action":"list"}`)
	if list["storage"] != "sqlite+files" || networkNum(list["inline_limit_bytes"]) != 65536 {
		t.Fatalf("unexpected storage contract: %v", list)
	}
	server.Wait(t.Context())
	enabled := false
	for _, cmd := range server.Commands() {
		if cmd.Method == "Network.enable" {
			enabled = true
		}
	}
	if !enabled {
		t.Fatal("network call must enable the CDP Network domain")
	}

	server.Push("Network.requestWillBeSent", map[string]any{
		"requestId": "r-bin", "type": "XHR",
		"request": map[string]any{
			"url": "https://api.test/image", "method": "POST",
			"headers":         map[string]any{"Content-Type": "application/octet-stream"},
			"postDataEntries": []any{map[string]any{"bytes": base64.StdEncoding.EncodeToString(req)}},
		},
	}, "")
	server.Push("Network.responseReceived", map[string]any{
		"requestId": "r-bin", "type": "XHR",
		"response": map[string]any{"status": 200, "statusText": "OK", "mimeType": "image/png",
			"headers": map[string]any{"Content-Type": "image/png"}},
	}, "")
	server.Push("Network.loadingFinished", map[string]any{"requestId": "r-bin", "encodedDataLength": len(resp)}, "")

	row := waitForNetworkRecord(t, service, "r-bin", true, true)
	if row["body_kind"] != "binary" || networkNum(row["status"]) != 200 {
		t.Fatalf("unexpected summary: %v", row)
	}
	if networkNum(row["body_size"]) != 100000 {
		t.Fatalf("body_size=%v want 100000", row["body_size"])
	}
	bodyFile, _ := row["body_file"].(string)
	reqFile, _ := row["req_file"].(string)
	if bodyFile == "" || reqFile == "" {
		t.Fatalf("oversized bodies must be external: %v", row)
	}
	if info, err := os.Stat(bodyFile); err != nil || info.Size() != int64(len(resp)) {
		t.Fatalf("response body file: %v %v", info, err)
	}
	if info, err := os.Stat(reqFile); err != nil || info.Size() != int64(len(req)) {
		t.Fatalf("request body file: %v %v", info, err)
	}
	if !strings.Contains(bodyFile, "bodies") || !strings.Contains(reqFile, "bodies") {
		t.Fatalf("body files must live under bodies/: %q %q", bodyFile, reqFile)
	}

	// Default body read is a head/tail hex preview that marks the payload external.
	preview := networkCall(t, service, `{"action":"body","request_id":"r-bin","side":"response"}`)
	if preview["ok"] != true || preview["kind"] != "binary" || preview["magic"] != "png" ||
		preview["external"] != true || preview["file"] != bodyFile || networkNum(preview["size"]) != 100000 {
		t.Fatalf("body preview=%v", preview)
	}
	if _, ok := preview["head_hex"].([]any); !ok {
		t.Fatalf("binary preview must include head_hex: %v", preview)
	}
	if networkNum(preview["omitted_bytes"]) <= 0 {
		t.Fatalf("missing omitted_bytes: %v", preview)
	}

	// Request side decodes postDataEntries into raw bytes and reports its magic.
	reqBody := networkCall(t, service, `{"action":"body","request_id":"r-bin","side":"request"}`)
	if reqBody["ok"] != true || reqBody["kind"] != "binary" || reqBody["magic"] != "elf" ||
		reqBody["external"] != true || reqBody["file"] != reqFile || networkNum(reqBody["size"]) != 70000 {
		t.Fatalf("request body preview=%v", reqBody)
	}

	// Byte range reads via ReadAt and renders hex lines.
	chunk := networkCall(t, service, `{"action":"body","request_id":"r-bin","side":"response","offset":0,"length":16}`)
	if chunk["ok"] != true || networkNum(chunk["length"]) != 16 || chunk["has_more"] != true || networkNum(chunk["size"]) != 100000 {
		t.Fatalf("range=%v", chunk)
	}
	if lines, ok := chunk["hex"].([]any); !ok || len(lines) != 1 || !strings.Contains(lines[0].(string), "89504e47") {
		t.Fatalf("range hex=%v", chunk["hex"])
	}

	// Search streams the external binary file without skipping it as media? The
	// binary body carries an ASCII marker; matchTermsInFile scans it.
	found := networkCall(t, service, `{"action":"search","pattern":"PAYLOAD-MARKER-IN-BINARY","scope":"response"}`)
	if found["ok"] != true || found["count"] == 0 {
		t.Fatalf("search external body=%v", found)
	}

	// External-only filter and delete/clear lifecycle.
	external := networkCall(t, service, `{"action":"list","external_only":true}`)
	if external["total"] == nil {
		t.Fatalf("external_only list=%v", external)
	}
	if deleted := networkCall(t, service, `{"action":"delete","request_id":"r-bin"}`); deleted["ok"] != true {
		t.Fatalf("delete=%v", deleted)
	}
	if _, err := os.Stat(bodyFile); !os.IsNotExist(err) {
		t.Fatalf("deleting the record must reclaim its body file: %v", err)
	}
}

func TestNetworkDecodesLazyBinaryBodyAndTextLines(t *testing.T) {
	// The runtime returns binary PNG bytes base64-encoded; auto cache is off so
	// the body action must fetch it lazily and classify it as binary.
	small := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x01, 0x02, 0x03}
	server, service := newNetworkTestService(t, base64.StdEncoding.EncodeToString(small), true)
	if put := networkCall(t, service, `{"action":"config","cache_body":false}`); put["cache_body"] != false {
		t.Fatalf("config=%v", put)
	}
	// Starting the capture is separate from policy configuration.
	_ = networkCall(t, service, `{"action":"list"}`)
	server.Push("Network.requestWillBeSent", map[string]any{
		"requestId": "r-png", "type": "Image",
		"request": map[string]any{"url": "https://api.test/tiny.png", "method": "GET"},
	}, "")
	server.Push("Network.responseReceived", map[string]any{
		"requestId": "r-png", "type": "Image",
		"response": map[string]any{"status": 200, "mimeType": "image/png"},
	}, "")
	server.Push("Network.loadingFinished", map[string]any{"requestId": "r-png", "encodedDataLength": len(small)}, "")

	row := waitForNetworkRecord(t, service, "r-png", false, false)
	if row["body_file"] != nil {
		t.Fatalf("cache_body=false must not cache the body automatically: %v", row)
	}
	body := networkCall(t, service, `{"action":"body","request_id":"r-png","side":"response"}`)
	if body["ok"] != true || body["kind"] != "binary" || body["magic"] != "png" || networkNum(body["size"]) != float64(len(small)) {
		t.Fatalf("lazy binary body=%v", body)
	}
	if lines, ok := body["hex"].([]any); !ok || len(lines) != 1 || !strings.Contains(lines[0].(string), "89504e470d0a1a0a") {
		t.Fatalf("inline binary hex=%v", body["hex"])
	}
	if _, external := body["external"]; external {
		t.Fatalf("small body must stay inline: %v", body)
	}

	// A 70KB JSON response is classified text and externalised; line reads
	// and pretty formatting work on the file without loading it as one blob.
	var buf bytes.Buffer
	buf.WriteString("{\n")
	line := `  "key": "` + strings.Repeat("x", 200) + `",` + "\n"
	for i := 0; i < 400; i++ {
		buf.WriteString(line)
	}
	buf.WriteString(`  "end": true` + "\n}")
	largeText := buf.String()
	if len(largeText) <= 65536 {
		t.Fatalf("test text must exceed 64KB, got %d", len(largeText))
	}
	server2, service2 := newNetworkTestService(t, largeText, false)
	_ = networkCall(t, service2, `{"action":"list"}`)
	server2.Wait(t.Context())
	server2.Push("Network.requestWillBeSent", map[string]any{
		"requestId": "r-text", "type": "XHR",
		"request": map[string]any{"url": "https://api.test/data.json", "method": "GET",
			"headers": map[string]any{"Content-Type": "application/json"}},
	}, "")
	server2.Push("Network.responseReceived", map[string]any{
		"requestId": "r-text", "type": "XHR",
		"response": map[string]any{"status": 200, "mimeType": "application/json",
			"headers": map[string]any{"Content-Type": "application/json; charset=utf-8"}},
	}, "")
	server2.Push("Network.loadingFinished", map[string]any{"requestId": "r-text", "encodedDataLength": len(largeText)}, "")
	textRow := waitForNetworkRecord(t, service2, "r-text", true, false)
	if textRow["body_kind"] != "text" || networkNum(textRow["body_size"]) != float64(len(largeText)) || textRow["body_file"] == nil {
		t.Fatalf("large text row=%v", textRow)
	}
	preview := networkCall(t, service2, `{"action":"body","request_id":"r-text","head_bytes":64,"tail_bytes":16}`)
	if preview["ok"] != true || preview["kind"] != "text" || preview["external"] != true {
		t.Fatalf("text preview=%v", preview)
	}
	tailText, _ := preview["tail_text"].(string)
	if _, ok := preview["head_text"].(string); !ok || !strings.HasSuffix(tailText, "\n}") {
		t.Fatalf("text preview head/tail=%v", preview)
	}
	lines := networkCall(t, service2, `{"action":"body","request_id":"r-text","lines":[1,2]}`)
	if lines["ok"] != true || lines["has_more"] != true || !strings.Contains(lines["content"].(string), `"key"`) {
		t.Fatalf("text lines=%v", lines)
	}
}

func TestAfterLaunchEnablesNetworkCaptureByDefault(t *testing.T) {
	server, service := newNetworkTestService(t, `{"ok":true}`, false)
	service.AfterLaunch(context.Background(), testAppID)
	server.Wait(t.Context())
	enabled := false
	for _, cmd := range server.Commands() {
		if cmd.Method == "Network.enable" {
			enabled = true
		}
	}
	if !enabled {
		t.Fatal("AfterLaunch must enable CDP Network capture without a network tool call")
	}
	server.Push("Network.requestWillBeSent", map[string]any{
		"requestId": "r-auto", "type": "XHR",
		"request": map[string]any{"url": "https://api.test/auto", "method": "GET"},
	}, "")
	server.Push("Network.responseReceived", map[string]any{
		"requestId": "r-auto", "type": "XHR",
		"response": map[string]any{"status": 200, "mimeType": "application/json",
			"headers": map[string]any{"Content-Type": "application/json"}},
	}, "")
	server.Push("Network.loadingFinished", map[string]any{"requestId": "r-auto", "encodedDataLength": 11}, "")
	row := waitForNetworkRecord(t, service, "r-auto", true, false)
	if row["body_kind"] != "text" || networkNum(row["body_size"]) != 11 {
		t.Fatalf("auto-captured row=%v", row)
	}
}

func TestNetworkCapturesWebSocketBinaryFrames(t *testing.T) {
	server, service := newNetworkTestService(t, "", false)
	_ = networkCall(t, service, `{"action":"list"}`)
	server.Wait(t.Context())

	frame := bytes.Repeat([]byte{0x00, 0x01, 0xfe, 0xff}, 70000/4)
	server.Push("Network.webSocketCreated", map[string]any{"requestId": "ws-1", "url": "wss://ws.test/socket"}, "")
	server.Push("Network.webSocketFrameReceived", map[string]any{
		"requestId": "ws-1",
		"response":  map[string]any{"opcode": 2, "payloadData": base64.StdEncoding.EncodeToString(frame)},
	}, "")
	server.Push("Network.webSocketFrameSent", map[string]any{
		"requestId": "ws-1",
		"response":  map[string]any{"opcode": 1, "payloadData": "hello"},
	}, "")

	var frames []map[string]any
	deadline := time.Now().Add(4 * time.Second)
	for {
		result := networkCall(t, service, `{"action":"ws","request_id":"ws-1","include_payload":true}`)
		if raw, ok := result["frames"].([]any); ok && len(raw) >= 2 {
			for _, item := range raw {
				if row, ok := item.(map[string]any); ok {
					frames = append(frames, row)
				}
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("websocket frames not captured: %v", result)
		}
		time.Sleep(25 * time.Millisecond)
	}

	var binary, text map[string]any
	for _, row := range frames {
		if networkNum(row["opcode"]) == 2 {
			binary = row
		} else if networkNum(row["opcode"]) == 1 {
			text = row
		}
	}
	if binary == nil || text == nil {
		t.Fatalf("frames=%v", frames)
	}
	if networkNum(binary["size"]) != float64(len(frame)) || binary["external"] != true {
		t.Fatalf("binary frame=%v", binary)
	}
	payloadFile, _ := binary["payload_file"].(string)
	if info, err := os.Stat(payloadFile); err != nil || info.Size() != int64(len(frame)) {
		t.Fatalf("websocket payload file: %v %v", info, err)
	}
	if preview, ok := binary["payload_preview"].(map[string]any); !ok || preview["kind"] != "binary" {
		t.Fatalf("binary frame preview=%v", binary["payload_preview"])
	}
	if text["payload"] != "hello" || text["external"] != nil {
		t.Fatalf("text frame=%v", text)
	}
}
