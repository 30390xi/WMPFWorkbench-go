package bridge

import "encoding/json"

// diagnostic deliberately constructs a new event. Never pass through strings
// from the page, including URLs, console arguments and exception messages.
func diagnostic(method string, raw json.RawMessage) map[string]any {
	fields := map[string]any{}
	switch method {
	case "Page.domContentEventFired", "Page.loadEventFired", "Page.frameNavigated",
		"Network.requestWillBeSent", "Network.loadingFinished", "Network.loadingFailed":
	case "Network.responseReceived":
		var p struct{ Response struct{ Status int } }
		if json.Unmarshal(raw, &p) == nil && p.Response.Status >= 100 && p.Response.Status <= 599 {
			fields["status"] = p.Response.Status
		}
	case "Runtime.consoleAPICalled", "Runtime.exceptionThrown":
		type location struct {
			LineNumber   *int
			ColumnNumber *int
		}
		var p struct {
			Type             string
			StackTrace       struct{ CallFrames []location }
			ExceptionDetails struct {
				location
				Exception struct{ ClassName string }
			}
		}
		if json.Unmarshal(raw, &p) != nil {
			return nil
		}
		var loc location
		if method == "Runtime.exceptionThrown" {
			loc = p.ExceptionDetails.location
			switch class := p.ExceptionDetails.Exception.ClassName; class {
			case "Error", "TypeError", "RangeError", "ReferenceError", "SyntaxError", "URIError", "EvalError", "AggregateError":
				fields["class"] = class
			}
		} else {
			switch p.Type {
			case "warning", "warn":
				fields["level"] = "warn"
			case "log", "debug", "info", "assert", "error":
				fields["level"] = p.Type
			default:
				fields["level"] = "other"
			}
			if len(p.StackTrace.CallFrames) != 0 {
				loc = p.StackTrace.CallFrames[0]
			}
		}
		if loc.LineNumber != nil && *loc.LineNumber >= 0 {
			fields["lineNumber"] = *loc.LineNumber
		}
		if loc.ColumnNumber != nil && *loc.ColumnNumber >= 0 {
			fields["columnNumber"] = *loc.ColumnNumber
		}
	default:
		return nil
	}
	return map[string]any{"method": method, "params": fields}
}
