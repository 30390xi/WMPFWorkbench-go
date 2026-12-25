package login

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"wmpf-lab/session/toolkit"
)

type tools struct {
	byName map[string]toolkit.Tool
}

func registerTools(deps Deps) *tools {
	t := &tools{byName: map[string]toolkit.Tool{}}
	Register(toolkit.Func(func(tool toolkit.Tool) { t.byName[tool.Name] = tool }), deps)
	return t
}

func (t *tools) call(ctx context.Context, name, args string) (map[string]any, error) {
	tool, ok := t.byName[name]
	if !ok {
		return nil, errors.New("no tool " + name)
	}
	value, err := tool.Call(ctx, json.RawMessage(args))
	if err != nil {
		return nil, err
	}
	encoded, _ := json.Marshal(value)
	var out map[string]any
	if err := json.Unmarshal(encoded, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func TestRegisterExposesBothToolsWithContractNames(t *testing.T) {
	ts := registerTools(Deps{})
	for _, name := range []string{"login_status", "login"} {
		if _, ok := ts.byName[name]; !ok {
			t.Fatalf("tool %s is missing", name)
		}
	}
	status := ts.byName["login_status"]
	var schema map[string]any
	if err := json.Unmarshal([]byte(status.Schema), &schema); err != nil || schema["type"] != "object" || len(schema["properties"].(map[string]any)) != 0 {
		t.Fatalf("login_status schema = %s", status.Schema)
	}
	if err := json.Unmarshal([]byte(ts.byName["login"].Schema), &schema); err != nil {
		t.Fatalf("login schema is not JSON: %v", err)
	}
	props := schema["properties"].(map[string]any)
	for _, name := range []string{"action", "login_id", "timeout_seconds"} {
		if _, ok := props[name]; !ok {
			t.Fatalf("login schema lacks %s", name)
		}
	}
}

func TestMissingAccountServiceNeverFallsBackToNativeLogin(t *testing.T) {
	ts := registerTools(Deps{})
	st, err := ts.call(context.Background(), "login_status", `{}`)
	if err != nil || st["state"] != "unknown" || st["valid"] != false || st["ok"] != false {
		t.Fatalf("unconfigured service: status=%v err=%v", st, err)
	}
	if _, err := ts.call(context.Background(), "login", `{"action":"start"}`); err == nil {
		t.Fatal("login started without wx-dump")
	}
}
