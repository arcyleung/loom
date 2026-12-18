package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"loom/internal/event"
	"loom/internal/redact"
	"loom/internal/settings"
	"loom/internal/trajectory"
	"net/http"
	"strings"
	"time"
)

// HTTP interface of the head settings (UI only; there is deliberately no MCP
// tool for any of this).

// settingsHTTP serves GET /api/v1/settings (no secrets) and PUT
// /api/v1/settings (partial update, see SettingsPatch).
func (s *Server) settingsHTTP(w http.ResponseWriter, r *http.Request) {
	if s.Settings == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "unavailable", "detail": "settings are not available on this head"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, s.Settings.View())
	case http.MethodPut, http.MethodPatch:
		var p settings.SettingsPatch
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&p); err != nil {
			// The decoder's message can quote input; keep it generic.
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "detail": "the body must be a JSON object {stenographer: {...}, reset: [...], clear_key: bool}"})
			return
		}
		ch, err := s.Settings.Update(p)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_settings", "detail": err.Error()})
			return
		}
		if len(ch.Changed) > 0 {
			s.logSettingsChange(r.Context(), ch)
		}
		v := s.Settings.View()
		writeJSON(w, http.StatusOK, map[string]any{"schema": v.Schema, "settings": v, "changed": ch.Changed})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// logSettingsChange records a settings event and a log line: which fields
// changed and the switch, never values.
func (s *Server) logSettingsChange(ctx context.Context, ch settings.SettingsChange) {
	onOff := map[bool]string{true: "on", false: "off"}
	text := "stenographer settings changed: " + strings.Join(ch.Changed, ", ")
	if ch.Enabled != ch.EnabledBefore {
		text += "; stenographer turned " + onOff[ch.Enabled]
	}
	s.Log.Info("settings changed", "changed", strings.Join(ch.Changed, ","), "stenographer", onOff[ch.Enabled])
	if s.Events == nil {
		return
	}
	if _, err := s.Events.Append(ctx, event.Event{Kind: event.EventSettings, Source: "ui", Actor: "human", Text: text,
		Attrs: map[string]any{"changed": ch.Changed, "enabled": ch.Enabled, "enabled_before": ch.EnabledBefore}}); err != nil {
		s.Log.Warn("settings event not recorded", "error", err)
	}
}

// settingsTestClient is used by the connection test.
var settingsTestClient = &http.Client{Timeout: 10 * time.Second}

type stenoTestRequest struct {
	Host  string `json:"host"`
	Key   string `json:"key"`
	Model string `json:"model"`
}

// settingsStenoTestHTTP serves POST /api/v1/settings/steno/test
// {host?, key?, model?}: one GET {host}/models with the key, then checks the
// model is listed. Empty fields use the effective settings. No completion
// is requested, so it costs no tokens.
func (s *Server) settingsStenoTestHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if s.Settings == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "unavailable", "detail": "settings are not available on this head"})
		return
	}
	var req stenoTestRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil && err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "detail": "the body must be a JSON object {host?, key?, model?}"})
		return
	}
	cfg := s.Settings.StenoConfig()
	for _, f := range []struct {
		name string
		val  string
		dst  *string
	}{{"host", req.Host, &cfg.Host}, {"key", req.Key, &cfg.Key}, {"model", req.Model, &cfg.Model}} {
		if strings.TrimSpace(f.val) == "" {
			continue
		}
		raw, _ := json.Marshal(f.val)
		v, err := settings.ParseStenoField(f.name, raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_settings", "detail": err.Error()})
			return
		}
		*f.dst = v.(string)
	}
	if cfg.Host == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_settings", "detail": "no stenographer host configured"})
		return
	}
	writeJSON(w, http.StatusOK, stenoConnectionTest(r.Context(), settingsTestClient, cfg))
}

// stenoConnectionTest lists the endpoint's models. Errors are redacted.
func stenoConnectionTest(ctx context.Context, client *http.Client, cfg settings.StenoConfig) map[string]any {
	out := map[string]any{"ok": false, "model": cfg.Model, "key_sent": cfg.Key != ""}
	fail := func(format string, args ...any) map[string]any {
		out["detail"] = redact.ClipHeadTail(trajectory.RedactCredentials(fmt.Sprintf(format, args...), cfg.Key, cfg.Host), 400)
		return out
	}
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(cfg.Host, "/")+"/models", nil)
	if err != nil {
		return fail("bad request: %v", err)
	}
	if cfg.Key != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.Key)
	}
	resp, err := client.Do(req)
	out["latency_ms"] = time.Since(start).Milliseconds()
	if err != nil {
		return fail("could not reach the host: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	out["http_status"] = resp.StatusCode
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return fail("the host rejected the API key (HTTP %d) - %s", resp.StatusCode, strings.TrimSpace(string(body)))
	case resp.StatusCode/100 != 2:
		return fail("HTTP %d from GET /models: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &list); err != nil || list.Data == nil {
		return fail("connected (HTTP %d), but GET /models did not return a model list", resp.StatusCode)
	}
	ids := make([]string, 0, len(list.Data))
	listed := false
	for _, m := range list.Data {
		ids = append(ids, m.ID)
		listed = listed || m.ID == cfg.Model
	}
	out["models"], out["model_listed"] = len(ids), listed
	if !listed {
		sample := ids[:min(len(ids), 8)]
		return fail("connected and the key was accepted, but model %q is not listed (%d models: %s)", cfg.Model, len(ids), strings.Join(sample, ", "))
	}
	out["ok"] = true
	out["detail"] = fmt.Sprintf("connected; the key was accepted and model %s is listed (%d models)", cfg.Model, len(ids))
	return out
}
