package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"wmpf-lab/bridge/cdp"
	"wmpf-lab/session/toolkit"
)

// Called with mu held. A new target invalidates cursors and wakes pending reads.
func (r *Runtime) resetDiagnostics(active bool) {
	r.network = networkSummary{}
	if r.events != nil {
		r.events.Close()
		r.events = nil
	}
	if active {
		r.events = cdp.NewBuffer(1024, 512<<10)
		r.network.Statuses = make(map[int]uint64)
	}
}

func (r *Runtime) recordDiagnostic(event map[string]any) {
	r.mu.Lock()
	buffer := r.events
	if buffer != nil {
		r.network.observe(event)
	}
	r.mu.Unlock()
	if buffer != nil {
		buffer.Append(event)
	}
}

func (r *Runtime) diagnosticTools() []toolkit.Tool {
	const common = `{"type":"object","additionalProperties":false,"properties":{"session_id":{"type":"string"},"since":{"type":"string"},"limit":{"type":"integer","minimum":1,"maximum":200},"wait_ms":{"type":"integer","minimum":0,"maximum":3000},`
	return []toolkit.Tool{{
		Name:        "cdp_events",
		Description: "Read diagnostic metadata for page lifecycle, console, exceptions and request status. No URLs, payloads or raw messages. Pass next_cursor as since, or use since=now to bookmark.",
		Schema:      common + `"method_filter":{"type":"array","items":{"type":"string"},"maxItems":32},"max_bytes":{"type":"integer","minimum":2048,"maximum":40000}}}`,
		Call:        r.readEvents,
	}, {
		Name:        "console.list",
		Description: "Read console levels and the first call site's zero-based line and column, without message text or arguments. Error includes assertions. Pass next_cursor as since.",
		Schema:      common + `"level":{"type":"string","enum":["all","log","warn","error","info","debug","assert"]}}}`,
		Call:        r.readConsole,
	}}
}

type eventQuery struct {
	Session string `json:"session_id"`
	Since   string `json:"since"`
	Limit   int    `json:"limit"`
	WaitMS  int    `json:"wait_ms"`
}

func decodeQuery(raw json.RawMessage, target any) error {
	if len(raw) == 0 {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(target)
}

func (r *Runtime) readEvents(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		eventQuery
		Methods  []string `json:"method_filter"`
		MaxBytes int      `json:"max_bytes"`
	}
	args.Limit, args.MaxBytes = 50, 32000
	if err := decodeQuery(raw, &args); err != nil {
		return nil, err
	}
	if args.MaxBytes == 0 {
		return nil, errors.New("max_bytes must be between 2048 and 40000")
	}
	return r.diagnosticPage(ctx, args.eventQuery, cdp.ReadOptions{Methods: args.Methods, MaxBytes: args.MaxBytes})
}

func (r *Runtime) readConsole(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		eventQuery
		Level string `json:"level"`
	}
	args.Limit, args.Level = 100, "all"
	if err := decodeQuery(raw, &args); err != nil {
		return nil, err
	}
	switch args.Level {
	case "all", "log", "warn", "error", "info", "debug", "assert":
	default:
		return nil, errors.New("invalid console level")
	}
	return r.diagnosticPage(ctx, args.eventQuery, cdp.ReadOptions{Methods: []string{"Runtime.consoleAPICalled"}, Level: args.Level})
}

func (r *Runtime) diagnosticBuffer(ctx context.Context, session string) (*cdp.Buffer, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	buffer := r.events
	r.mu.Unlock()
	status := r.Status(ctx)
	if buffer == nil || !status.Ready || !status.Started || session != "" && session != status.AppID {
		return nil, errors.New("no matching active debug session")
	}
	return buffer, nil
}

func (r *Runtime) diagnosticPage(ctx context.Context, query eventQuery, opts cdp.ReadOptions) (cdp.Page, error) {
	if query.Limit < 1 || query.Limit > 200 {
		return cdp.Page{}, errors.New("limit must be between 1 and 200")
	}
	buffer, err := r.diagnosticBuffer(ctx, query.Session)
	if err != nil {
		return cdp.Page{}, err
	}
	opts.Limit, opts.WaitMS, opts.Since = query.Limit, query.WaitMS, query.Since
	page, err := buffer.Read(ctx, opts)
	if err != nil {
		return cdp.Page{}, err
	}
	r.mu.Lock()
	current := buffer == r.events
	r.mu.Unlock()
	if !current || page.ConnectionState == "closed" {
		return cdp.Page{}, errors.New("debug session changed during read")
	}
	return page, nil
}
