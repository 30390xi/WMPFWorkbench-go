//go:build unix

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"maps"

	"wmpf-lab/bridge/cdp"
)

// Counters cover the entire current connection, including events no longer
// retained in the cursor buffer. A request can generate several events.
type networkSummary struct {
	Requests      uint64         `json:"request_events"`
	Responses     uint64         `json:"response_events"`
	Finished      uint64         `json:"loading_finished"`
	Failed        uint64         `json:"loading_failed"`
	UnknownStatus uint64         `json:"unknown_status"`
	Statuses      map[int]uint64 `json:"http_statuses"`
}

func (s networkSummary) snapshot() networkSummary {
	s.Statuses = maps.Clone(s.Statuses)
	return s
}

// Called under Runtime.mu with the bridge's normalized diagnostic fields.
func (s *networkSummary) observe(event map[string]any) {
	switch event["method"] {
	case "Network.requestWillBeSent":
		s.Requests++
	case "Network.loadingFinished":
		s.Finished++
	case "Network.loadingFailed":
		s.Failed++
	case "Network.responseReceived":
		s.Responses++
		params, _ := event["params"].(map[string]any)
		if code, ok := params["status"].(int); ok {
			s.Statuses[code]++
		} else {
			s.UnknownStatus++
		}
	}
}

func (r *Runtime) readNetwork(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		eventQuery
		Action     string `json:"action"`
		OnlyFailed bool   `json:"only_failed"`
		StatusMin  *int   `json:"status_min"`
	}
	args.Action, args.Limit = "list", 50
	if err := decodeQuery(raw, &args); err != nil {
		return nil, err
	}
	switch args.Action {
	case "list":
		opts := cdp.ReadOptions{Methods: []string{"Network.*"}, OnlyFailed: args.OnlyFailed}
		if args.StatusMin != nil {
			opts.StatusMin = *args.StatusMin
			if opts.StatusMin < 100 || opts.StatusMin > 599 {
				return nil, errors.New("status_min must be between 100 and 599")
			}
		}
		return r.diagnosticPage(ctx, args.eventQuery, opts)
	case "summary":
		if args.OnlyFailed || args.StatusMin != nil || args.Since != "" || args.WaitMS != 0 || args.Limit != 50 {
			return nil, errors.New("network filters and pagination require action=list")
		}
		buffer, err := r.diagnosticBuffer(ctx, args.Session)
		if err != nil {
			return nil, err
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if buffer != r.events {
			return nil, errors.New("debug session changed during read")
		}
		return r.network.snapshot(), nil
	default:
		return nil, errors.New("network supports list or summary")
	}
}
