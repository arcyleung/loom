package settings

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSettingsMergeAndReset(t *testing.T) {
	env, err := StenoEnvFromGetenv(func(k string) string {
		return map[string]string{"LOOM_STENOGRAPHER_HOST": "https://env.example.invalid/v1", "LOOM_STENOGRAPHER_KEY": testStenoKey, "LOOM_STENOGRAPHER_MODEL": "env-model"}[k]
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "data", "json")
	s, err := OpenSettingsStore(path, env)
	if err != nil {
		t.Fatal(err)
	}
	c := s.StenoConfig()
	if c.Enabled || c.Host != "https://env.example.invalid/v1" || c.Model != "env-model" || c.Backend != "chat" || c.Every != time.Hour {
		t.Fatalf("env defaults: %+v", c)
	}
	var got []StenoConfig
	s.OnStenoChange(func(c StenoConfig) { got = append(got, c) })
	ch, err := patchJSON(t, s, `{"stenographer":{"enabled":true,"model":"saved-model","every":"30m","concurrency":4,"host":"https://saved.example.invalid/v1/"}}`)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(ch.Changed, ",") != "enabled,host,model,every,concurrency" || ch.EnabledBefore || !ch.Enabled {
		t.Fatalf("change = %+v", ch)
	}
	c = s.StenoConfig()
	if !c.Enabled || c.Model != "saved-model" || c.Every != 30*time.Minute || c.Concurrency != 4 || c.Host != "https://saved.example.invalid/v1" || c.Key != testStenoKey {
		t.Fatalf("merged: %+v", c)
	}
	if len(got) != 1 || got[0] != c {
		t.Fatalf("subscriber got %+v", got)
	}
	v := s.View().Stenographer.Fields
	if v["model"].Source != "saved" || v["model"].Default != "env-model" || v["backend"].Source != "default" || v["host"].Source != "saved" || v["key"].Source != "env" {
		t.Fatalf("sources: %s", mustJSON(v))
	}
	// Mode 0600, and a reopened store sees the saved values.
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("settings file mode: %v %v", fi.Mode(), err)
	}
	s2, err := OpenSettingsStore(path, env)
	if err != nil || s2.StenoConfig() != c {
		t.Fatalf("reload: %+v %v", s2.StenoConfig(), err)
	}
	// Reset returns to the env default; null does the same.
	if _, err := patchJSON(t, s, `{"reset":["model"],"stenographer":{"every":null}}`); err != nil {
		t.Fatal(err)
	}
	c = s.StenoConfig()
	if c.Model != "env-model" || c.Every != time.Hour || s.View().Stenographer.Fields["model"].Source != "env" {
		t.Fatalf("after reset: %+v", c)
	}
	// No change: no write, no notification.
	n := len(got)
	if ch, err := patchJSON(t, s, `{"stenographer":{"concurrency":4}}`); err != nil || len(ch.Changed) != 0 || len(got) != n {
		t.Fatalf("no-op update: %+v %v", ch, err)
	}
	// In memory without a data dir.
	mem, _ := OpenSettingsStore("", env)
	if _, err := patchJSON(t, mem, `{"stenographer":{"model":"m2"}}`); err != nil || mem.StenoConfig().Model != "m2" || mem.Persisted() {
		t.Fatal("in-memory store")
	}
}

func TestSettingsKeyWriteOnly(t *testing.T) {
	env, _ := StenoEnvFromGetenv(func(string) string { return "" })
	path := filepath.Join(t.TempDir(), "json")
	s, _ := OpenSettingsStore(path, env)
	// The switch cannot be turned on without a host and key.
	if _, err := patchJSON(t, s, `{"stenographer":{"enabled":true}}`); err == nil || !strings.Contains(err.Error(), "no stenographer host") {
		t.Fatalf("enabled without a host: %v", err)
	}
	if _, err := patchJSON(t, s, `{"stenographer":{"enabled":true,"host":"https://h.example.invalid/v1"}}`); err == nil || !strings.Contains(err.Error(), "no API key") {
		t.Fatalf("enabled without a key: %v", err)
	}
	if v := s.View().Stenographer; v.CanEnable || v.EnableBlocker == "" {
		t.Fatalf("blocker: %+v", v)
	}
	if _, err := patchJSON(t, s, `{"stenographer":{"enabled":true,"host":"https://h.example.invalid/v1","key":"`+testSavedKey+`"}}`); err != nil {
		t.Fatal(err)
	}
	// An empty key leaves it unchanged.
	for _, body := range []string{`{"stenographer":{"key":""}}`, `{"stenographer":{"key":"   "}}`, `{"stenographer":{"key":null}}`} {
		if _, err := patchJSON(t, s, body); err != nil || s.StenoConfig().Key != testSavedKey {
			t.Fatalf("%s changed the key: %v", body, err)
		}
	}
	view := mustJSON(s.View())
	if strings.Contains(view, testSavedKey) || !strings.Contains(view, `"key":{"set":true,"source":"saved"`) {
		t.Fatalf("view = %s", view)
	}
	// The file holds the key (it is the store), with mode 0600.
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), testSavedKey) {
		t.Fatal("saved key not persisted")
	}
	// Clearing the key while on is refused (it would block the switch).
	if _, err := patchJSON(t, s, `{"clear_key":true}`); err == nil {
		t.Fatal("cleared the only key while on")
	}
	if _, err := patchJSON(t, s, `{"clear_key":true,"stenographer":{"enabled":false}}`); err != nil || s.StenoConfig().Key != "" {
		t.Fatalf("clear key: %v", err)
	}
	if v := s.View().Stenographer.Fields["key"]; *v.Set || v.Source != "default" {
		t.Fatalf("key after clear: %s", mustJSON(v))
	}
}

func TestSettingsValidation(t *testing.T) {
	env, _ := StenoEnvFromGetenv(func(string) string { return "" })
	s, _ := OpenSettingsStore("", env)
	for _, tc := range []struct{ body, want string }{
		{`{"stenographer":{"host":"ftp://h.example.invalid"}}`, "http(s)"},
		{`{"stenographer":{"host":"not a url"}}`, "http(s)"},
		{`{"stenographer":{"host":"https://user:pw@h.example.invalid/v1"}}`, "credentials"},
		{`{"stenographer":{"host":""}}`, "empty"},
		{`{"stenographer":{"every":"soon"}}`, "duration"},
		{`{"stenographer":{"every":"10s"}}`, "duration"},
		{`{"stenographer":{"concurrency":0}}`, "between 1 and 16"},
		{`{"stenographer":{"concurrency":99}}`, "between 1 and 16"},
		{`{"stenographer":{"daily_tokens":1.5}}`, "integer"},
		{`{"stenographer":{"every_steps":-1}}`, "between"},
		{`{"stenographer":{"max_input_tokens":"lots"}}`, "integer"},
		{`{"stenographer":{"backend":"vllm"}}`, "chat or codex"},
		{`{"stenographer":{"model":"two words"}}`, "model"},
		{`{"stenographer":{"key":"has space"}}`, "key"},
		{`{"stenographer":{"websocket":"yes"}}`, "true or false"},
		{`{"stenographer":{"bogus":1}}`, "unknown setting"},
		{`{"reset":["bogus"]}`, "unknown setting"},
	} {
		if _, err := patchJSON(t, s, tc.body); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.body, err, tc.want)
		} else if strings.Contains(err.Error(), "has space") || strings.Contains(err.Error(), "user:pw") {
			t.Errorf("%s: error echoes the value: %v", tc.body, err)
		}
	}
	// A bad field rejects the whole patch.
	if _, err := patchJSON(t, s, `{"stenographer":{"model":"ok-model","concurrency":0}}`); err == nil || s.StenoConfig().Model != "gpt-6-sol" {
		t.Fatal("partial patch applied")
	}
	// A corrupt or invalid file is an error, not silently replaced.
	path := filepath.Join(t.TempDir(), "json")
	_ = os.WriteFile(path, []byte(`{"stenographer":{"concurrency":500}}`), 0o600)
	if _, err := OpenSettingsStore(path, env); err == nil {
		t.Fatal("invalid saved value accepted")
	}
}

const testSavedKey = "sk-saved-settings-key-fedcba9876543210"

func patchJSON(t *testing.T, s *SettingsStore, body string) (SettingsChange, error) {
	t.Helper()
	var p SettingsPatch
	if err := json.Unmarshal([]byte(body), &p); err != nil {
		t.Fatal(err)
	}
	return s.Update(p)
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

const testStenoKey = "sk-test-steno-key-0123456789abcdef"
