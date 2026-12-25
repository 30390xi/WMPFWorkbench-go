//go:build unix

package session

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMaskAccountBlanksLongDigitRunsOnLoginLinesOnly(t *testing.T) {
	line := `{"event":"applet","kind":"get_user_info","code":0,"message":"type=1 uin=2384917234 scene=0"}`
	event := maskAccount(Event{})
	if err := json.Unmarshal([]byte(line), &event); err != nil {
		t.Fatal(err)
	}
	event = maskAccount(event)
	if event.Message != "type=1 uin=********** scene=0" {
		t.Fatalf("message = %q", event.Message)
	}
	raw, _ := json.Marshal(event)
	encoded := string(raw)
	if strings.Contains(encoded, "2384917234") {
		t.Fatalf("the account number reached the event: %s", encoded)
	}

	for kind, want := range map[string]string{
		"third_app_login": "type=1 length=20 response={\"uin\":\"1234567\"}",
		"auto_login":      "uin=1234567 ok",
		"applet_event":    "code 1234567890 stays",
	} {
		event = maskAccount(Event{Name: "applet", Kind: kind, Message: want})
		if kind == "applet_event" {
			if event.Message != want {
				t.Fatalf("applet_event must be left alone: %q", event.Message)
			}
		} else if event.Message == want || strings.Contains(event.Message, "1234567") {
			t.Fatalf("%s was not masked: %q", kind, event.Message)
		}
	}

	rawLine := maskAccount(Event{Name: "stdout", Text: "login uin 2384917234 at 1700000000 code 405"})
	if rawLine.Text != "login uin ********** at ********** code 405" {
		t.Fatalf("stdout text = %q", rawLine.Text)
	}
}
