package netdb

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBodyStorageInlineThresholdAndExternalFile(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(filepath.Join(dir, "network.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()

	small := []byte("small-body")
	large := bytes.Repeat([]byte("0123456789abcdef"), 8192) // 128KB
	if len(large) <= MaxInlineBody {
		t.Fatal("test payload must exceed MaxInlineBody")
	}
	store.Enqueue(&Record{
		RequestID: "req-large", SessionID: "s1", AppID: "s1", URL: "https://a.test/large", Method: "POST",
		ReqBody: small, ReqKind: "text", ReqSize: int64(len(small)),
		Body: large, BodyKind: "binary", BodySize: int64(len(large)),
		StartedMS: time.Now().UnixMilli(),
	})
	store.Flush(2 * time.Second)

	meta, err := store.GetMeta(ctx, "req-large")
	if err != nil {
		t.Fatal(err)
	}
	if meta.BodyFile == "" {
		t.Fatal("oversized response body must be externalized to a file")
	}
	if len(meta.Body) != 0 {
		t.Fatalf("oversized body must not stay inline, got %d bytes", len(meta.Body))
	}
	if meta.BodySize != int64(len(large)) || meta.BodyTruncated {
		t.Fatalf("body size=%d truncated=%v", meta.BodySize, meta.BodyTruncated)
	}
	info, err := os.Stat(meta.BodyFile)
	if err != nil {
		t.Fatalf("external body file missing: %v", err)
	}
	if info.Size() != int64(len(large)) || info.Mode().Perm() != 0o600 {
		t.Fatalf("external file size=%d mode=%o", info.Size(), info.Mode().Perm())
	}
	if meta.ReqFile != "" || !bytes.Equal(meta.ReqBody, small) {
		t.Fatalf("small request body must stay inline: file=%q body=%q", meta.ReqFile, meta.ReqBody)
	}

	// Head/tail reads only the requested windows from the external file.
	head, tail, total, fromFile, err := ReadBodyHeadTail(meta.Body, meta.BodyFile, 16, 8)
	if err != nil || !fromFile || total != int64(len(large)) {
		t.Fatalf("head/tail: total=%d fromFile=%v err=%v", total, fromFile, err)
	}
	if !bytes.Equal(head, large[:16]) || !bytes.Equal(tail, large[len(large)-8:]) {
		t.Fatalf("head=%q tail=%q", head, tail)
	}

	// Byte range reads via ReadAt without loading the whole file.
	chunk, total, hasMore, err := ReadBodyRange(nil, meta.BodyFile, 100, 32)
	if err != nil || total != int64(len(large)) || !hasMore || !bytes.Equal(chunk, large[100:132]) {
		t.Fatalf("range: total=%d more=%v chunk=%q err=%v", total, hasMore, chunk, err)
	}
	last, _, hasMore, err := ReadBodyRange(nil, meta.BodyFile, int64(len(large)-4), 16)
	if err != nil || hasMore || !bytes.Equal(last, large[len(large)-4:]) {
		t.Fatalf("last range: more=%v chunk=%q err=%v", hasMore, last, err)
	}

	// Lists expose metadata without copying the payload.
	records, totalRecords, err := store.List(ctx, Query{SessionID: "s1", BodyKind: "binary", ExternalOnly: true, Limit: 10})
	if err != nil || totalRecords != 1 || len(records) != 1 {
		t.Fatalf("list: total=%d records=%d err=%v", totalRecords, len(records), err)
	}
	if records[0].BodyFile != meta.BodyFile || records[0].BodySize != int64(len(large)) {
		t.Fatalf("listed metadata=%+v", records[0])
	}

	// Deleting the record reclaims its external body file.
	if err := store.Delete(ctx, "req-large"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(meta.BodyFile); !os.IsNotExist(err) {
		t.Fatalf("orphan body file survived delete: %v", err)
	}
}

func TestPrepareBodyValueFallsBackToTruncatedInline(t *testing.T) {
	// A file path that cannot be a directory forces the atomic write to fail.
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte("z"), MaxInlineBody+4096)
	pb := prepareBodyValue("id-1", "resp", data, false, filepath.Join(blocker, "bodies"))
	if pb.file != "" {
		t.Fatal("failed write must not report an external file")
	}
	if len(pb.blob) != MaxInlineBody || !pb.truncated || pb.size != int64(len(data)) {
		t.Fatalf("fallback blob=%d truncated=%v size=%d", len(pb.blob), pb.truncated, pb.size)
	}
}

func TestBodyLinesAndTextRange(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(filepath.Join(dir, "network.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()

	lines := bytes.Repeat([]byte("line-content-0123456789\n"), 4096) // >64KB text
	store.Enqueue(&Record{RequestID: "req-text", SessionID: "s1", URL: "https://a.test/text",
		Body: lines, BodyKind: "text", BodySize: int64(len(lines)), StartedMS: time.Now().UnixMilli()})
	store.Flush(2 * time.Second)
	meta, err := store.GetMeta(ctx, "req-text")
	if err != nil || meta.BodyFile == "" {
		t.Fatalf("text body should be external: meta=%+v err=%v", meta, err)
	}
	content, hasMore, err := ReadBodyLines(nil, meta.BodyFile, 2, 3, false)
	if err != nil || !hasMore {
		t.Fatalf("lines: hasMore=%v err=%v", hasMore, err)
	}
	want := "line-content-0123456789\nline-content-0123456789"
	if content != want {
		t.Fatalf("lines content=%q want %q", content, want)
	}
	// Beyond the end returns no extra lines and no more.
	_, more, err := ReadBodyLines(nil, meta.BodyFile, 999999, 1000000, false)
	if err != nil || more {
		t.Fatalf("tail lines: more=%v err=%v", more, err)
	}
}

func TestWSFrameExternalized(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(filepath.Join(dir, "network.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()

	payload := bytes.Repeat([]byte{0x89, 0x50, 0x4e, 0x47}, 20000) // 80KB binary
	if err := store.AddWSFrame(ctx, WSFrame{RequestID: "ws1", URL: "wss://ws.test/s",
		Direction: "received", Opcode: 2, Payload: payload, TSMS: time.Now().UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	small := []byte("hello")
	if err := store.AddWSFrame(ctx, WSFrame{RequestID: "ws1", URL: "wss://ws.test/s",
		Direction: "sent", Opcode: 1, Payload: small, TSMS: time.Now().UnixMilli() + 1}); err != nil {
		t.Fatal(err)
	}
	frames, err := store.ListWSFrames(ctx, "ws1", "", 10, true)
	if err != nil || len(frames) != 2 {
		t.Fatalf("frames=%d err=%v", len(frames), err)
	}
	var big, tiny *WSFrame
	for i := range frames {
		if frames[i].Opcode == 2 {
			big = &frames[i]
		} else {
			tiny = &frames[i]
		}
	}
	if big == nil || tiny == nil {
		t.Fatalf("missing frames: %+v", frames)
	}
	if big.PayloadFile == "" || len(big.Payload) != 0 || big.Size != len(payload) {
		t.Fatalf("oversized frame must be external: %+v", big)
	}
	hb, tb, total, _, err := ReadBodyHeadTail(nil, big.PayloadFile, 8, 8)
	if err != nil || total != int64(len(payload)) || !bytes.Equal(hb, payload[:8]) || !bytes.Equal(tb, payload[len(payload)-8:]) {
		t.Fatalf("frame head/tail: total=%d err=%v", total, err)
	}
	if tiny.PayloadFile != "" || !bytes.Equal(tiny.Payload, small) {
		t.Fatalf("small frame must stay inline: %+v", tiny)
	}
}
