package mcpserver

import (
	"regexp"
	"strings"
)

type statusOptions struct {
	Diagnostics bool `json:"include_diagnostics"`
	Processes   bool `json:"include_processes"`
}

type hostProcess struct {
	PID  int    `json:"pid"`
	Role string `json:"role"`
}

type diagnostics struct {
	Events        int            `json:"events_considered"`
	UnhandledAPIs map[string]int `json:"unhandled_js_apis"`
}

type statusReport struct {
	Status
	Diagnostics *diagnostics   `json:"diagnostics,omitempty"`
	Processes   *[]hostProcess `json:"processes,omitempty"`
}

var callbackName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.]{0,95}$`)

// Keep the host's event history private. Its free text can contain URLs,
// account details and encoded payloads. The callback code is a request ID,
// not a launch result.
func statusResult(status Status, opts statusOptions) statusReport {
	out := statusReport{Status: status}
	if opts.Processes {
		processes := []hostProcess{}
		if status.Host == "running" && status.PID > 0 {
			processes = append(processes, hostProcess{PID: status.PID, Role: "host"})
		}
		out.Processes = &processes
	}
	if opts.Diagnostics {
		out.Diagnostics = &diagnostics{Events: len(status.LastEvents), UnhandledAPIs: make(map[string]int)}
	}
	if len(status.LastEvents) == 0 {
		return out
	}
	out.LastEvents = make([]Event, len(status.LastEvents))
	for i, event := range status.LastEvents {
		public := Event{Time: event.Time, Name: event.Name, Kind: event.Kind, Code: event.Code}
		if appIDPattern.MatchString(event.AppID) {
			public.AppID = event.AppID
		}
		switch event.Kind {
		case "js_api_handler", "applet_event_handler", "common_event":
			public.Code = 0
			name, _, _ := strings.Cut(event.Message, " ")
			if callbackName.MatchString(name) {
				public.Message = name
				// The standalone host returns unhandled for every JS API callback.
				if opts.Diagnostics && event.Name == "applet" && event.Kind == "js_api_handler" {
					out.Diagnostics.UnhandledAPIs[name]++
				}
			}
		}
		out.LastEvents[i] = public
	}
	return out
}
