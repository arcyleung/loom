package loom

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testSavedKey = "sk-saved-settings-key-fedcba9876543210"

func patchJSON(t *testing.T, s *SettingsStore, body string) (SettingsChange, error) {
	t.Helper()
	var p SettingsPatch
	if err := json.Unmarshal([]byte(body), &p); err != nil {
		t.Fatal(err)
	}
	return s.Update(p)
}

func rawRequest(t *testing.T, h http.Handler, method, path, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func TestSettingsMergeAndReset(t *testing.T) {
	env, err := StenoEnvFromGetenv(func(k string) string {
		return map[string]string{"LOOM_STENOGRAPHER_HOST": "https://env.example.invalid/v1", "LOOM_STENOGRAPHER_KEY": testStenoKey, "LOOM_STENOGRAPHER_MODEL": "env-model"}[k]
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "data", "settings.json")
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
	path := filepath.Join(t.TempDir(), "settings.json")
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
	path := filepath.Join(t.TempDir(), "settings.json")
	_ = os.WriteFile(path, []byte(`{"stenographer":{"concurrency":500}}`), 0o600)
	if _, err := OpenSettingsStore(path, env); err == nil {
		t.Fatal("invalid saved value accepted")
	}
}

// settingsFixture wires a stenographer to a settings store like main does.
func settingsFixture(t *testing.T, f *stenoFixture) *SettingsStore {
	t.Helper()
	env, _ := StenoEnvFromGetenv(func(string) string { return "" })
	st, err := OpenSettingsStore(filepath.Join(t.TempDir(), "settings.json"), env)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := patchJSON(t, st, fmt.Sprintf(`{"stenographer":{"host":%q,"key":%q,"model":"test-model"}}`, f.llm.srv.URL+"/v1", testStenoKey)); err != nil {
		t.Fatal(err)
	}
	f.steno.Reconfigure(st.StenoConfig())
	st.OnStenoChange(f.steno.Reconfigure)
	return st
}

func TestStenoSwitchStopsAndResumes(t *testing.T) {
	ctx := context.Background()
	f := newStenoFixture(t, StenoOptions{Every: time.Hour})
	st := settingsFixture(t, f) // switch off (the env default)
	f.scan(t, blindTurn(1, "build", "make"))
	f.steno.started = time.Now().Add(-2 * time.Hour)
	if b, err := f.steno.Pass(ctx); b != nil || err != nil {
		t.Fatalf("pass while off: %+v %v", b, err)
	}
	if _, _, err := f.steno.TranscribeNow(ctx, f.agent, 0); err == nil || !strings.Contains(err.Error(), "switched off") {
		t.Fatalf("transcribe_now while off: %v", err)
	}
	if s, _ := f.steno.Status(ctx); s.Enabled || s.Switch || s.State != "disabled" || s.DisabledReason != "switched off in Settings" || s.Backlog[0].NextDue != nil {
		t.Fatalf("status while off: %+v", s)
	}
	if len(f.llm.requests()) != 0 {
		t.Fatal("backend called while off")
	}
	// On: the schedule restarts from now, so the agent waits one interval.
	if _, err := patchJSON(t, st, `{"stenographer":{"enabled":true}}`); err != nil {
		t.Fatal(err)
	}
	if s, _ := f.steno.Status(ctx); !s.Enabled || !s.Switch || s.State != "idle" {
		t.Fatalf("status when on: %+v", s)
	}
	if b, _ := f.steno.Pass(ctx); b != nil {
		t.Fatal("fired immediately on resume")
	}
	f.steno.mu.Lock()
	f.steno.started = time.Now().Add(-61 * time.Minute)
	f.steno.mu.Unlock()
	if b, _ := f.steno.Pass(ctx); b == nil || b.Jobs != 1 {
		t.Fatalf("pass after resume: %+v", b)
	}
	// Off again: nothing more is sent, even when due.
	f.scan(t, blindTurn(2, "again", "make"))
	if _, err := patchJSON(t, st, `{"stenographer":{"enabled":false}}`); err != nil {
		t.Fatal(err)
	}
	f.steno.mu.Lock()
	f.steno.lastRun[f.agent] = time.Now().Add(-3 * time.Hour)
	f.steno.mu.Unlock()
	if b, _ := f.steno.Pass(ctx); b != nil || len(f.llm.requests()) != 1 {
		t.Fatalf("sent while off: %+v %d", b, len(f.llm.requests()))
	}
	// The budget keeps counting today's tokens across the toggle.
	if s, _ := f.steno.Status(ctx); s.TokensToday != 1500 {
		t.Fatalf("tokens today = %d", s.TokensToday)
	}
}

func TestStenoReconfigureNextPass(t *testing.T) {
	ctx := context.Background()
	f := newStenoFixture(t, StenoOptions{})
	st := settingsFixture(t, f)
	if _, err := patchJSON(t, st, `{"stenographer":{"enabled":true}}`); err != nil {
		t.Fatal(err)
	}
	f.scan(t, blindTurn(1, "one", "make"))
	f.scan(t, blindTurn(2, "two", "make"))
	f.scan(t, blindTurn(3, "three", "make"))
	if b, _, err := f.steno.TranscribeNow(ctx, f.agent, 1); err != nil || b.Jobs != 1 {
		t.Fatalf("first: %+v %v", b, err)
	}
	// New host and model: the next request goes to the new endpoint.
	llm2 := newFakeLLM(t)
	if _, err := patchJSON(t, st, fmt.Sprintf(`{"stenographer":{"host":%q,"model":"model-2","daily_tokens":50000}}`, llm2.srv.URL+"/v1")); err != nil {
		t.Fatal(err)
	}
	_, jobs, err := f.steno.TranscribeNow(ctx, f.agent, 1)
	if err != nil || len(jobs) != 1 || jobs[0].Model != "model-2" || jobs[0].Status != JobDone {
		t.Fatalf("second: %+v %v", jobs, err)
	}
	if len(f.llm.requests()) != 1 || len(llm2.requests()) != 1 || !strings.Contains(llm2.requests()[0], `"model":"model-2"`) {
		t.Fatalf("requests: old %d new %d", len(f.llm.requests()), len(llm2.requests()))
	}
	if s, _ := f.steno.Status(ctx); s.Model != "model-2" || s.DailyTokens != 50000 || s.TokensToday != 3000 {
		t.Fatalf("status: %+v", s)
	}
	// Backend: codex without an executable disables with a reason; with one
	// it becomes the backend of the next job.
	lookPathOrig := lookPath
	lookPath = func(string) (string, error) { return "", os.ErrNotExist }
	defer func() { lookPath = lookPathOrig }()
	if _, err := patchJSON(t, st, `{"stenographer":{"backend":"codex"}}`); err != nil {
		t.Fatal(err)
	}
	if s, _ := f.steno.Status(ctx); s.Enabled || !s.Switch || !strings.Contains(s.DisabledReason, "codex") || s.Backend != "codex" {
		t.Fatalf("codex without executable: %+v", s)
	}
	lookPath = func(string) (string, error) { return "/bin/false", nil }
	if _, err := patchJSON(t, st, `{"stenographer":{"websocket":false}}`); err != nil {
		t.Fatal(err)
	}
	if rt := f.steno.rt.Load(); !rt.active() || rt.backend.name() != "codex" || rt.backend.(*codexBackend).websocket {
		t.Fatalf("codex runtime: %+v", rt)
	}
	if _, err := patchJSON(t, st, `{"reset":["backend","websocket"]}`); err != nil || f.steno.rt.Load().backend.name() != "chat" {
		t.Fatalf("back to chat: %v", err)
	}
}

func TestStenoLastSuccess(t *testing.T) {
	ctx := context.Background()
	f := newStenoFixture(t, StenoOptions{})
	if s, _ := f.steno.Status(ctx); s.LastSuccessAt != nil || !strings.Contains(mustJSON(s), `"last_success_at":null`) {
		t.Fatalf("never: %+v", s.LastSuccessAt)
	}
	f.scan(t, blindTurn(1, "one", "make"))
	f.scan(t, blindTurn(2, "two", "make"))
	f.scan(t, blindTurn(3, "three", "make"))
	if b, _, _ := f.steno.TranscribeNow(ctx, f.agent, 1); b.Jobs != 1 {
		t.Fatal("first job")
	}
	s, _ := f.steno.Status(ctx)
	first := s.LastSuccessAt
	if first == nil || time.Since(*first) > time.Minute || s.RecentJobs[0].Finished == nil || !s.RecentJobs[0].Finished.Equal(*first) {
		t.Fatalf("after a done job: %v %+v", first, s.RecentJobs)
	}
	// A failed job does not move it; a later done job does.
	f.llm.status = http.StatusTooManyRequests
	time.Sleep(5 * time.Millisecond)
	_, _, _ = f.steno.TranscribeNow(ctx, f.agent, 1)
	if s, _ := f.steno.Status(ctx); !s.LastSuccessAt.Equal(*first) || s.RecentJobs[0].Status != JobError {
		t.Fatalf("after an error: %v", s.LastSuccessAt)
	}
	f.llm.status = 0
	_, _, _ = f.steno.TranscribeNow(ctx, f.agent, 1)
	if s, _ := f.steno.Status(ctx); s.LastSuccessAt == nil || !s.LastSuccessAt.After(*first) {
		t.Fatalf("after a second done job: %v vs %v", s.LastSuccessAt, first)
	}
}

// fakeModels serves GET /v1/models for the connection test.
func fakeModels(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Method != http.MethodGet {
			http.Error(w, "only GET /v1/models", http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+testSavedKey {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = fmt.Fprintf(w, `{"error":"bad key %s"}`, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
			return
		}
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"model-a"},{"id":"test-model"}]}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestSettingsHTTPAndMCP covers the HTTP API, the settings event, the
// connection test, and that the key appears in no response, status, MCP
// output, event or log line, and that MCP cannot change settings.
func TestSettingsHTTPAndMCP(t *testing.T) {
	s, h := liveLayoutServer(t)
	s.MCP.ReadOnly = false
	var logs bytes.Buffer
	s.Log = slog.New(slog.NewTextHandler(&logs, nil))
	if code, _ := rawRequest(t, h, http.MethodGet, "/api/v1/settings", ""); code != http.StatusServiceUnavailable {
		t.Fatalf("no store: %d", code)
	}
	env, _ := StenoEnvFromGetenv(func(string) string { return "" })
	s.Settings, _ = OpenSettingsStore(filepath.Join(t.TempDir(), "settings.json"), env)
	llm := newFakeLLM(t)
	steno, _ := NewStenographer(s.Events, StenoOptions{Off: true, Logger: s.Log})
	steno.Reconfigure(s.Settings.StenoConfig())
	s.Settings.OnStenoChange(steno.Reconfigure)
	s.Steno = steno

	// Unauthenticated requests are refused.
	req := httptest.NewRequest(http.MethodPut, "/api/v1/settings", strings.NewReader(`{"stenographer":{"enabled":false}}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated PUT: %d", rec.Code)
	}
	var all []string
	code, body := rawRequest(t, h, http.MethodPut, "/api/v1/settings", fmt.Sprintf(`{"stenographer":{"enabled":true,"host":%q,"key":%q,"model":"test-model"}}`, llm.srv.URL+"/v1", testSavedKey))
	all = append(all, body)
	if code != 200 || !strings.Contains(body, `"changed":["enabled","host","key","model"]`) {
		t.Fatalf("PUT: %d %s", code, body)
	}
	code, body = rawRequest(t, h, http.MethodGet, "/api/v1/settings", "")
	all = append(all, body)
	if code != 200 || !strings.Contains(body, `"key":{"set":true,"source":"saved"`) || !strings.Contains(body, `"can_enable":true`) {
		t.Fatalf("GET: %d %s", code, body)
	}
	if code, body := rawRequest(t, h, http.MethodPut, "/api/v1/settings", `{"stenographer":{"every":"5s"}}`); code != 400 || !strings.Contains(body, "invalid_settings") {
		t.Fatalf("invalid PUT: %d %s", code, body)
	}
	if code, body := rawRequest(t, h, http.MethodPut, "/api/v1/settings", `{"stenographer":{},"other":1}`); code != 400 || !strings.Contains(body, "invalid_json") {
		t.Fatalf("unknown top-level field: %d %s", code, body)
	}
	// Status (HTTP and MCP) reflects the switch, never the key or host.
	code, body = rawRequest(t, h, http.MethodGet, "/api/v1/steno/status", "")
	all = append(all, body)
	if code != 200 || !strings.Contains(body, `"enabled":true`) || !strings.Contains(body, `"switch":true`) || !strings.Contains(body, `"last_success_at":null`) {
		t.Fatalf("status: %d %s", code, body)
	}
	out := mustJSON(callTool(t, h, "steno_status", map[string]any{}))
	all = append(all, out)
	if !strings.Contains(out, `\"switch\":true`) && !strings.Contains(out, `"switch":true`) {
		t.Fatalf("steno_status = %s", out)
	}
	// The settings event names the fields, not their values.
	evs, _ := s.Events.Query(context.Background(), EventQuery{Kinds: []string{EventSettings}})
	if len(evs) != 1 || !strings.Contains(evs[0].Text, "host, key, model") || !strings.Contains(evs[0].Text, "turned on") || evs[0].Attrs["enabled"] != true {
		t.Fatalf("settings events: %s", mustJSON(evs))
	}
	all = append(all, mustJSON(evs))
	// Connection test against a fake /models: wrong key, then the saved key
	// via a form override, then an unlisted model.
	models := fakeModels(t)
	code, body = rawRequest(t, h, http.MethodPost, "/api/v1/settings/steno/test", fmt.Sprintf(`{"host":%q,"key":"sk-wrong-key-123"}`, models.URL+"/v1"))
	all = append(all, body)
	if code != 200 || !strings.Contains(body, `"ok":false`) || !strings.Contains(body, "rejected the API key") || strings.Contains(body, "sk-wrong-key-123") || strings.Contains(body, models.URL) {
		t.Fatalf("test with a wrong key: %d %s", code, body)
	}
	code, body = rawRequest(t, h, http.MethodPost, "/api/v1/settings/steno/test", fmt.Sprintf(`{"host":%q}`, models.URL+"/v1"))
	all = append(all, body)
	if code != 200 || !strings.Contains(body, `"ok":true`) || !strings.Contains(body, `"model_listed":true`) {
		t.Fatalf("test: %d %s", code, body)
	}
	code, body = rawRequest(t, h, http.MethodPost, "/api/v1/settings/steno/test", fmt.Sprintf(`{"host":%q,"model":"model-z"}`, models.URL+"/v1"))
	if code != 200 || !strings.Contains(body, `"ok":false`) || !strings.Contains(body, "not listed") {
		t.Fatalf("test unlisted model: %d %s", code, body)
	}
	if code, _ := rawRequest(t, h, http.MethodPost, "/api/v1/settings/steno/test", `{"host":"gopher://x"}`); code != 400 {
		t.Fatalf("test bad host: %d", code)
	}
	// Errors are redacted with every key and host configured so far, also
	// after the key changed.
	if _, err := s.Settings.Update(SettingsPatch{Stenographer: map[string]json.RawMessage{"key": json.RawMessage(`"sk-second-key-0000"`)}}); err != nil {
		t.Fatal(err)
	}
	steno.recordError("agent-1", "job-1", fmt.Errorf("upstream echoed %s and sk-second-key-0000 at %s/chat/completions", testSavedKey, llm.srv.URL+"/v1"))
	st, _ := steno.Status(context.Background())
	if e := mustJSON(st.Errors); strings.Contains(e, "sk-second-key-0000") || strings.Contains(e, llm.srv.URL) || !strings.Contains(e, "stenographer host") {
		t.Fatalf("errors not redacted: %s", e)
	}
	all = append(all, mustJSON(st))
	all = append(all, logs.String())
	for i, b := range all {
		if strings.Contains(b, testSavedKey) {
			t.Errorf("output %d contains the key: %s", i, b)
		}
	}
	// MCP cannot change settings: no tool for it, even read-write.
	_, resp := mcpPost(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, bearer)
	var list struct {
		Tools []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
		} `json:"tools"`
	}
	_ = json.Unmarshal([]byte(mustJSON(resp.Result)), &list)
	if len(list.Tools) == 0 {
		t.Fatal("no tools listed")
	}
	for _, tool := range list.Tools {
		if strings.Contains(tool.Name, "setting") || strings.Contains(tool.Name, "config") || strings.Contains(tool.Name, "steno") && tool.Name != "steno_status" {
			t.Errorf("MCP tool %s could change settings", tool.Name)
		}
	}
	for _, name := range []string{"update_settings", "set_settings", "settings"} {
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": map[string]any{"stenographer": map[string]any{"enabled": false}}}})
		_, r := mcpPost(t, h, string(b), bearer)
		if r.Error == nil && !strings.Contains(mustJSON(r.Result), `"isError":true`) {
			t.Errorf("MCP %s succeeded: %s", name, mustJSON(r))
		}
	}
	if c := s.Settings.StenoConfig(); !c.Enabled || c.Key != "sk-second-key-0000" {
		t.Fatal("settings changed over MCP")
	}
}
