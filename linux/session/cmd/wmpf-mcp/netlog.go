package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"wmpf-lab/session/toolkit"
)

const maxNetLog = 64 << 20

func netLogTool(dir string) (toolkit.Tool, error) {
	base, err := filepath.Abs(dir)
	if err != nil {
		return toolkit.Tool{}, err
	}
	base, err = filepath.EvalSymlinks(base)
	if err != nil {
		return toolkit.Tool{}, err
	}
	info, err := os.Stat(base)
	if err != nil || !info.IsDir() || filepath.Dir(base) == base {
		return toolkit.Tool{}, errors.New("-netlog-dir requires a dedicated directory")
	}
	return toolkit.Tool{
		Name:        "netlog",
		Description: "Discover local Chromium NetLog files in -netlog-dir or analyze one by file name. Returns event and numeric error counts only. Never records traffic or returns request data.",
		Schema:      `{"type":"object","additionalProperties":false,"properties":{"action":{"type":"string","enum":["discover","analyze"],"default":"discover"},"path":{"type":"string"}}}`,
		Call: func(ctx context.Context, raw json.RawMessage) (any, error) {
			args := struct {
				Action string `json:"action"`
				Path   string `json:"path"`
			}{Action: "discover"}
			if len(raw) > 0 {
				decoder := json.NewDecoder(bytes.NewReader(raw))
				decoder.DisallowUnknownFields()
				if err := decoder.Decode(&args); err != nil {
					return nil, err
				}
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			root, err := os.OpenRoot(base)
			if err != nil {
				return nil, errors.New("NetLog directory unavailable")
			}
			defer root.Close()
			switch args.Action {
			case "discover":
				if args.Path != "" {
					return nil, errors.New("path requires action=analyze")
				}
				return discoverLogs(ctx, root)
			case "analyze":
				if !logName(args.Path) {
					return nil, errors.New("specify a .json or .netlog file name in -netlog-dir")
				}
				info, err := root.Lstat(args.Path)
				if errors.Is(err, os.ErrNotExist) {
					return map[string]any{"ok": false, "reason": "file_not_found"}, nil
				}
				if err != nil || !info.Mode().IsRegular() || info.Size() > maxNetLog {
					return nil, errors.New("expected a regular NetLog file up to 64 MiB")
				}
				file, err := root.Open(args.Path)
				if err != nil {
					return nil, errors.New("cannot open NetLog file")
				}
				defer file.Close()
				return summarizeLog(ctx, file)
			default:
				return nil, errors.New("expected discover or analyze")
			}
		},
	}, nil
}

func logName(name string) bool {
	return !strings.ContainsAny(name, `/\:`) && (strings.HasSuffix(name, ".json") || strings.HasSuffix(name, ".netlog"))
}

func discoverLogs(ctx context.Context, root *os.Root) (any, error) {
	dir, err := root.Open(".")
	if err != nil {
		return nil, errors.New("cannot list NetLog directory")
	}
	defer dir.Close()
	files := []string{}
	for {
		entries, err := dir.ReadDir(100)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, errors.New("cannot list NetLog directory")
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if !entry.Type().IsRegular() || !logName(entry.Name()) {
				continue
			}
			if len(files) == 100 {
				return map[string]any{"ok": true, "files": files, "truncated": true}, nil
			}
			files = append(files, entry.Name())
		}
	}
	return map[string]any{"ok": true, "files": files, "truncated": false}, nil
}

type ignoredLogField struct{}

func (*ignoredLogField) UnmarshalJSON([]byte) error { return nil }

// Decode each event separately. NetLog can include full request bodies and
// credentials, so never forward decoder errors or arbitrary log fields.
func summarizeLog(ctx context.Context, input io.Reader) (any, error) {
	bad := errors.New("invalid or incomplete Chromium NetLog")
	limited := &io.LimitedReader{R: input, N: maxNetLog + 1}
	d := json.NewDecoder(limited)
	delim := func(want json.Delim) bool {
		t, err := d.Token()
		return err == nil && t == want
	}
	if !delim('{') {
		return nil, bad
	}
	seen := false
	count, failures, pending := 0, 0, 0
	codes := map[int]int{}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return nil, bad
		}
		if key != "events" {
			if d.Decode(&ignoredLogField{}) != nil {
				return nil, bad
			}
			continue
		}
		if seen || !delim('[') {
			return nil, bad
		}
		seen = true
		for d.More() {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			var e struct {
				Type   *int `json:"type"`
				Params struct {
					Code int `json:"net_error"`
				} `json:"params"`
			}
			if d.Decode(&e) != nil || e.Type == nil {
				return nil, bad
			}
			count++
			code := e.Params.Code
			if code == -1 { // Chromium ERR_IO_PENDING
				pending++
			} else if code < -1 {
				failures++
				if code >= -9999 {
					codes[code]++
				}
			}
		}
		if !delim(']') {
			return nil, bad
		}
	}
	if !seen || !delim('}') {
		return nil, bad
	}
	if _, err := d.Token(); err != io.EOF || limited.N <= 0 {
		return nil, bad
	}
	return map[string]any{"ok": true, "events": count, "error_events": failures, "pending_events": pending, "net_errors": codes}, nil
}
