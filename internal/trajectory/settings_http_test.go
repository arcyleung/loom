package trajectory_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"loom/internal/event"
	"loom/internal/settings"
	"loom/internal/trajectory"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

const testSavedKey = "sk-saved-settings-key-fedcba9876543210"

func patchJSON(t *testing.T, s *settings.SettingsStore, body string) (settings.SettingsChange, error) {
	t.Helper()
	var p settings.SettingsPatch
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
	env, _ := settings.StenoEnvFromGetenv(func(string) string { return "" })
	s.Settings, _ = settings.OpenSettingsStore(filepath.Join(t.TempDir(), "settings.json"), env)
	llm := trajectory.NewFakeLLM(t)
	steno, _ := trajectory.NewStenographer(s.Events, trajectory.StenoOptions{Off: true, Logger: s.Log})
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
	code, body := rawRequest(t, h, http.MethodPut, "/api/v1/settings", fmt.Sprintf(`{"stenographer":{"enabled":true,"host":%q,"key":%q,"model":"test-model"}}`, llm.Srv.URL+"/v1", testSavedKey))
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
	evs, _ := s.Events.Query(context.Background(), trajectory.EventQuery{Kinds: []string{event.EventSettings}})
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
	if _, err := s.Settings.Update(settings.SettingsPatch{Stenographer: map[string]json.RawMessage{"key": json.RawMessage(`"sk-second-key-0000"`)}}); err != nil {
		t.Fatal(err)
	}
	steno.RecordError("agent-1", "job-1", fmt.Errorf("upstream echoed %s and sk-second-key-0000 at %s/chat/completions", testSavedKey, llm.Srv.URL+"/v1"))
	st, _ := steno.Status(context.Background())
	if e := mustJSON(st.Errors); strings.Contains(e, "sk-second-key-0000") || strings.Contains(e, llm.Srv.URL) || !strings.Contains(e, "stenographer host") {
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
