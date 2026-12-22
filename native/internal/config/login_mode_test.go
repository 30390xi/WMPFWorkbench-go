package config

import "testing"

func TestLoginModeNormalizesEmptyUnknownAndLegacy(t *testing.T) {
	for input, want := range map[string]string{
		"":         LoginModeDump,
		"dump":     LoginModeDump,
		" DDL ":    LoginModeDump,
		"weird":    LoginModeDump,
		"legacy":   LoginModeLegacy,
		" Legacy ": LoginModeLegacy,
	} {
		if got := LoginMode(Values{"login_mode": input}); got != want {
			t.Fatalf("LoginMode(%q)=%q, want %q", input, got, want)
		}
	}
	store := New(t.TempDir() + "/config.json")
	got, err := store.LoginMode()
	if err != nil || got != LoginModeDump {
		t.Fatalf("default LoginMode=%q err=%v", got, err)
	}
}
