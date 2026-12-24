package settings

import (
	"encoding/json"
	"errors"
	"fmt"
	"loom/internal/fsutil"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Head settings: the stenographer's master switch and endpoint, editable at
// runtime from the Settings tab. LOOM_STENOGRAPHER_* environment variables
// are the defaults; saved values override them and live in
// $LOOM_DATA_DIR/settings.json (mode 0600, written atomically), or in memory
// without a data dir. The API key is write-only: no view, status, log line or
// event carries it. Settings are changed only through the authenticated HTTP
// API used by the UI, never over MCP.

// StenoConfig is the stenographer's runtime configuration.
type StenoConfig struct {
	Enabled        bool
	Host           string
	Key            string
	Backend        string // chat | codex
	Model          string
	Websocket      bool
	Every          time.Duration
	EverySteps     int
	DailyTokens    int64
	Concurrency    int
	MaxInputTokens int
	// Narrator writes optional story narration for episodes (outcome-aware,
	// unlike the stenographer) through the same endpoint. Off by default.
	Narrator            bool
	NarratorDailyTokens int64
}

// Built-in stenographer defaults (used when neither env nor settings set a
// value).
const (
	stenoDefaultBackend        = "chat"
	stenoDefaultModel          = "gpt-6-sol"
	stenoDefaultEvery          = time.Hour
	stenoDefaultMaxInputTokens = 24000
	stenoDefaultConcurrency    = 2
	stenoDefaultDailyTokens    = 2_000_000
	narratorDefaultDailyTokens = 200_000
)

func (c *StenoConfig) ApplyDefaults() {
	if c.Backend == "" {
		c.Backend = stenoDefaultBackend
	}
	if c.Model == "" {
		c.Model = stenoDefaultModel
	}
	if c.Every <= 0 {
		c.Every = stenoDefaultEvery
	}
	if c.MaxInputTokens <= 0 {
		c.MaxInputTokens = stenoDefaultMaxInputTokens
	}
	if c.Concurrency <= 0 {
		c.Concurrency = stenoDefaultConcurrency
	}
	if c.DailyTokens <= 0 {
		c.DailyTokens = stenoDefaultDailyTokens
	}
	if c.NarratorDailyTokens <= 0 {
		c.NarratorDailyTokens = narratorDefaultDailyTokens
	}
}

// NarratorBlocker says why the narrator cannot run ("" when it can).
func (c StenoConfig) NarratorBlocker() string {
	switch {
	case !c.Narrator:
		return "narrator switched off in Settings"
	case c.Host == "":
		return "no host configured"
	case c.Key == "":
		return "no API key configured"
	}
	return ""
}

// EnableBlocker says why the switch cannot be on with this configuration
// ("" when it can).
func (c StenoConfig) EnableBlocker() string {
	switch {
	case c.Host == "":
		return "no stenographer host configured"
	case c.Key == "":
		return "no API key configured"
	}
	return ""
}

// stenoFields lists the stenographer settings in display order, with their
// environment variables.
var stenoFields = []struct{ name, env string }{
	{"enabled", "LOOM_STENOGRAPHER_ENABLED"},
	{"host", "LOOM_STENOGRAPHER_HOST"},
	{"key", "LOOM_STENOGRAPHER_KEY"},
	{"backend", "LOOM_STENOGRAPHER_BACKEND"},
	{"model", "LOOM_STENOGRAPHER_MODEL"},
	{"websocket", "LOOM_STENOGRAPHER_WEBSOCKET"},
	{"every", "LOOM_STENOGRAPHER_EVERY"},
	{"every_steps", "LOOM_STENOGRAPHER_EVERY_STEPS"},
	{"daily_tokens", "LOOM_STENOGRAPHER_DAILY_TOKENS"},
	{"concurrency", "LOOM_STENOGRAPHER_CONCURRENCY"},
	{"max_input_tokens", "LOOM_STENOGRAPHER_MAX_INPUT_TOKENS"},
	{"narrator", "LOOM_NARRATOR_ENABLED"},
	{"narrator_daily_tokens", "LOOM_NARRATOR_DAILY_TOKENS"},
}

func isStenoField(name string) bool {
	for _, f := range stenoFields {
		if f.name == name {
			return true
		}
	}
	return false
}

// StenoEnv holds the environment defaults: the configuration (built-in
// defaults filled in) and which fields the environment set.
type StenoEnv struct {
	Config StenoConfig
	Set    map[string]bool
}

// StenoEnvFromGetenv reads LOOM_STENOGRAPHER_*. LOOM_STENOGRAPHER_ENABLED
// defaults to false, so a fresh deployment sends nothing until the switch is
// turned on.
func StenoEnvFromGetenv(getenv func(string) string) (StenoEnv, error) {
	env := StenoEnv{Set: map[string]bool{}}
	c := &env.Config
	c.Websocket = true
	var errs []error
	for _, f := range stenoFields {
		v := strings.TrimSpace(getenv(f.env))
		if v == "" {
			continue
		}
		env.Set[f.name] = true
		switch f.name {
		case "enabled", "websocket", "narrator":
			b, err := strconv.ParseBool(v)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s must be true or false", f.env))
				continue
			}
			switch f.name {
			case "enabled":
				c.Enabled = b
			case "websocket":
				c.Websocket = b
			default:
				c.Narrator = b
			}
		case "host":
			c.Host = v
		case "key":
			c.Key = v
		case "backend":
			c.Backend = strings.ToLower(v)
			if c.Backend != "codex" && c.Backend != "chat" {
				errs = append(errs, fmt.Errorf("%s must be chat or codex", f.env))
			}
		case "model":
			c.Model = v
		case "every":
			d, err := time.ParseDuration(v)
			if err != nil || d <= 0 {
				errs = append(errs, fmt.Errorf("%s must be a positive duration such as 1h", f.env))
				continue
			}
			c.Every = d
		default:
			n, err := strconv.ParseInt(strings.ReplaceAll(v, "_", ""), 10, 64)
			if err != nil || n < 0 {
				errs = append(errs, fmt.Errorf("%s must be a non-negative integer", f.env))
				continue
			}
			switch f.name {
			case "every_steps":
				c.EverySteps = int(n)
			case "daily_tokens":
				c.DailyTokens = n
			case "concurrency":
				c.Concurrency = int(n)
			case "max_input_tokens":
				c.MaxInputTokens = int(n)
			case "narrator_daily_tokens":
				c.NarratorDailyTokens = n
			}
		}
	}
	c.ApplyDefaults()
	return env, errors.Join(errs...)
}

// Validation ranges for saved settings.
var stenoIntRanges = map[string][2]int64{
	"every_steps":           {0, 1_000_000},
	"daily_tokens":          {1000, 10_000_000_000},
	"concurrency":           {1, 16},
	"max_input_tokens":      {1000, 1_000_000},
	"narrator_daily_tokens": {1000, 1_000_000_000},
}

const (
	stenoMinEvery = time.Minute
	stenoMaxEvery = 7 * 24 * time.Hour
)

// ParseStenoField validates one saved/PUT value. Values are normalized to
// bool, string or int64. Errors never echo the value (it may be a key).
func ParseStenoField(name string, raw json.RawMessage) (any, error) {
	switch name {
	case "enabled", "websocket", "narrator":
		var b bool
		if err := json.Unmarshal(raw, &b); err != nil {
			return nil, fmt.Errorf("%s must be true or false", name)
		}
		return b, nil
	case "every_steps", "daily_tokens", "concurrency", "max_input_tokens", "narrator_daily_tokens":
		var n int64
		if err := json.Unmarshal(raw, &n); err != nil {
			return nil, fmt.Errorf("%s must be an integer", name)
		}
		r := stenoIntRanges[name]
		if n < r[0] || n > r[1] {
			return nil, fmt.Errorf("%s must be between %d and %d", name, r[0], r[1])
		}
		return n, nil
	}
	var v string
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("%s must be a string", name)
	}
	v = strings.TrimSpace(v)
	switch name {
	case "host":
		if v == "" {
			return nil, fmt.Errorf("host must not be empty (reset it to return to the env default)")
		}
		u, err := url.Parse(v)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || len(v) > 2048 {
			return nil, fmt.Errorf("host must be an http(s) base URL such as https://llm.example.invalid/v1")
		}
		if u.User != nil {
			return nil, fmt.Errorf("host must not contain credentials; use the API key field")
		}
		if u.RawQuery != "" || u.Fragment != "" {
			return nil, fmt.Errorf("host must not have a query or fragment")
		}
		return strings.TrimRight(v, "/"), nil
	case "key":
		if v == "" || len(v) > 4096 || strings.IndexFunc(v, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
			return nil, fmt.Errorf("key must be 1-4096 characters without spaces")
		}
		return v, nil
	case "backend":
		v = strings.ToLower(v)
		if v != "chat" && v != "codex" {
			return nil, fmt.Errorf("backend must be chat or codex")
		}
		return v, nil
	case "model":
		if v == "" || len(v) > 200 || strings.IndexFunc(v, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
			return nil, fmt.Errorf("model must be 1-200 characters without spaces")
		}
		return v, nil
	case "every":
		d, err := time.ParseDuration(v)
		if err != nil || d < stenoMinEvery || d > stenoMaxEvery {
			return nil, fmt.Errorf("every must be a duration between 1m and 168h, such as 30m or 1h")
		}
		return ShortDuration(d), nil
	}
	return nil, fmt.Errorf("unknown setting %q", name)
}

// ShortDuration formats d without zero units: 1h, 30m, 1h30m.
func ShortDuration(d time.Duration) string {
	out := d.String()
	if strings.HasSuffix(out, "m0s") {
		out = strings.TrimSuffix(out, "0s")
	}
	if strings.HasSuffix(out, "h0m") {
		out = strings.TrimSuffix(out, "0m")
	}
	return out
}

// applyStenoField sets a normalized value on c.
func applyStenoField(c *StenoConfig, name string, v any) {
	switch name {
	case "enabled":
		c.Enabled = v.(bool)
	case "websocket":
		c.Websocket = v.(bool)
	case "host":
		c.Host = v.(string)
	case "key":
		c.Key = v.(string)
	case "backend":
		c.Backend = v.(string)
	case "model":
		c.Model = v.(string)
	case "every":
		c.Every, _ = time.ParseDuration(v.(string))
	case "every_steps":
		c.EverySteps = int(v.(int64))
	case "daily_tokens":
		c.DailyTokens = v.(int64)
	case "concurrency":
		c.Concurrency = int(v.(int64))
	case "max_input_tokens":
		c.MaxInputTokens = int(v.(int64))
	case "narrator":
		c.Narrator = v.(bool)
	case "narrator_daily_tokens":
		c.NarratorDailyTokens = v.(int64)
	}
}

// stenoFieldValue is the display value of a (non-key) field.
func stenoFieldValue(c StenoConfig, name string) any {
	switch name {
	case "enabled":
		return c.Enabled
	case "websocket":
		return c.Websocket
	case "host":
		return c.Host
	case "backend":
		return c.Backend
	case "model":
		return c.Model
	case "every":
		return ShortDuration(c.Every)
	case "every_steps":
		return c.EverySteps
	case "daily_tokens":
		return c.DailyTokens
	case "concurrency":
		return c.Concurrency
	case "max_input_tokens":
		return c.MaxInputTokens
	case "narrator":
		return c.Narrator
	case "narrator_daily_tokens":
		return c.NarratorDailyTokens
	}
	return nil
}

// SettingsStore holds the saved settings over the environment defaults.
type SettingsStore struct {
	path string
	env  StenoEnv

	mu        sync.Mutex
	saved     map[string]any // stenographer field -> normalized value
	updatedAt time.Time
	subs      []func(StenoConfig)
}

type settingsFile struct {
	Version      int                        `json:"version"`
	UpdatedAt    time.Time                  `json:"updated_at"`
	Stenographer map[string]json.RawMessage `json:"stenographer"`
}

// OpenSettingsStore loads path ("" keeps settings in memory only).
func OpenSettingsStore(path string, env StenoEnv) (*SettingsStore, error) {
	if env.Set == nil {
		env.Set = map[string]bool{}
	}
	s := &SettingsStore{path: path, env: env, saved: map[string]any{}}
	if path == "" {
		return s, nil
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read settings: %w", err)
	}
	var f settingsFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("settings file %s is not valid JSON", path)
	}
	for name, raw := range f.Stenographer {
		v, err := ParseStenoField(name, raw)
		if err != nil {
			return nil, fmt.Errorf("settings file %s: %w", path, err)
		}
		s.saved[name] = v
	}
	s.updatedAt = f.UpdatedAt
	return s, nil
}

// Persisted reports whether settings are saved to disk.
func (s *SettingsStore) Persisted() bool { return s.path != "" }

func (s *SettingsStore) configLocked(saved map[string]any) StenoConfig {
	c := s.env.Config
	for name, v := range saved {
		applyStenoField(&c, name, v)
	}
	c.ApplyDefaults()
	return c
}

// StenoConfig is the effective stenographer configuration.
func (s *SettingsStore) StenoConfig() StenoConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.configLocked(s.saved)
}

// OnStenoChange registers fn to receive the new configuration after every
// change.
func (s *SettingsStore) OnStenoChange(fn func(StenoConfig)) {
	s.mu.Lock()
	s.subs = append(s.subs, fn)
	s.mu.Unlock()
}

// SettingField is one field of the settings view. Value and Default are
// never set for the key; KeySet/DefaultSet say whether one is configured.
type SettingField struct {
	Value      any    `json:"value,omitempty"`
	Set        *bool  `json:"set,omitempty"`
	Source     string `json:"source"` // saved | env | default
	Default    any    `json:"default,omitempty"`
	DefaultSet *bool  `json:"default_set,omitempty"`
	Env        string `json:"env"`
}

// StenoSettingsView is the stenographer part of GET /api/v1/settings.
type StenoSettingsView struct {
	Fields        map[string]SettingField `json:"fields"`
	Order         []string                `json:"order"`
	CanEnable     bool                    `json:"can_enable"`
	EnableBlocker string                  `json:"enable_blocker,omitempty"`
}

// SettingsView is GET /api/v1/settings. It carries no secrets.
type SettingsView struct {
	Schema       string            `json:"schema"`
	Persisted    bool              `json:"persisted"`
	UpdatedAt    *time.Time        `json:"updated_at,omitempty"`
	Stenographer StenoSettingsView `json:"stenographer"`
}

// View returns the settings without the API key.
func (s *SettingsStore) View() SettingsView {
	s.mu.Lock()
	defer s.mu.Unlock()
	eff := s.configLocked(s.saved)
	def := s.env.Config
	v := SettingsView{Schema: "loom.settings.v1", Persisted: s.Persisted(), Stenographer: StenoSettingsView{Fields: map[string]SettingField{}}}
	if !s.updatedAt.IsZero() {
		t := s.updatedAt
		v.UpdatedAt = &t
	}
	for _, f := range stenoFields {
		src := "default"
		if _, ok := s.saved[f.name]; ok {
			src = "saved"
		} else if s.env.Set[f.name] {
			src = "env"
		}
		sf := SettingField{Source: src, Env: f.env}
		if f.name == "key" {
			set, dset := eff.Key != "", def.Key != ""
			sf.Set, sf.DefaultSet = &set, &dset
			if !set {
				sf.Source = "default"
			}
		} else {
			sf.Value, sf.Default = stenoFieldValue(eff, f.name), stenoFieldValue(def, f.name)
		}
		v.Stenographer.Fields[f.name] = sf
		v.Stenographer.Order = append(v.Stenographer.Order, f.name)
	}
	v.Stenographer.EnableBlocker = eff.EnableBlocker()
	v.Stenographer.CanEnable = v.Stenographer.EnableBlocker == ""
	return v
}

// SettingsPatch is PUT /api/v1/settings: a partial update. In Stenographer,
// a field set to null returns to its env default and an empty key leaves the
// key unchanged; Reset lists fields to return to their env defaults;
// ClearKey removes the saved key.
type SettingsPatch struct {
	Stenographer map[string]json.RawMessage `json:"stenographer"`
	Reset        []string                   `json:"reset"`
	ClearKey     bool                       `json:"clear_key"`
}

// SettingsChange describes an applied update (no values, so it is safe to
// log).
type SettingsChange struct {
	Changed       []string `json:"changed"`
	EnabledBefore bool     `json:"enabled_before"`
	Enabled       bool     `json:"enabled"`
}

// Update validates and applies p, persists it and notifies subscribers. An
// invalid patch changes nothing.
func (s *SettingsStore) Update(p SettingsPatch) (SettingsChange, error) {
	s.mu.Lock()
	next := make(map[string]any, len(s.saved))
	for k, v := range s.saved {
		next[k] = v
	}
	var errs []error
	for _, name := range p.Reset {
		if !isStenoField(name) {
			errs = append(errs, fmt.Errorf("unknown setting %q", name))
			continue
		}
		delete(next, name)
	}
	if p.ClearKey {
		delete(next, "key")
	}
	names := make([]string, 0, len(p.Stenographer))
	for name := range p.Stenographer {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		raw := p.Stenographer[name]
		if !isStenoField(name) {
			errs = append(errs, fmt.Errorf("unknown setting %q", name))
			continue
		}
		trimmed := strings.TrimSpace(string(raw))
		if name == "key" && (trimmed == "null" || trimmed == `""`) {
			continue // an empty key field leaves the key unchanged
		}
		if name == "key" {
			var k string
			if json.Unmarshal(raw, &k) == nil && strings.TrimSpace(k) == "" {
				continue
			}
		}
		if trimmed == "null" {
			delete(next, name)
			continue
		}
		v, err := ParseStenoField(name, raw)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		next[name] = v
	}
	if err := errors.Join(errs...); err != nil {
		s.mu.Unlock()
		return SettingsChange{}, err
	}
	before, after := s.configLocked(s.saved), s.configLocked(next)
	if after.Enabled {
		if b := after.EnableBlocker(); b != "" {
			s.mu.Unlock()
			return SettingsChange{}, fmt.Errorf("the stenographer cannot be on: %s", b)
		}
	}
	ch := SettingsChange{Changed: []string{}, EnabledBefore: before.Enabled, Enabled: after.Enabled}
	for _, f := range stenoFields {
		ov, oldOK := s.saved[f.name]
		nv, newOK := next[f.name]
		if oldOK != newOK || ov != nv {
			ch.Changed = append(ch.Changed, f.name)
		}
	}
	if len(ch.Changed) == 0 {
		s.mu.Unlock()
		return ch, nil
	}
	now := time.Now().UTC()
	if s.path != "" {
		f := settingsFile{Version: 1, UpdatedAt: now, Stenographer: map[string]json.RawMessage{}}
		for k, v := range next {
			b, _ := json.Marshal(v)
			f.Stenographer[k] = b
		}
		if err := fsutil.WriteFileAtomic(s.path, f); err != nil {
			s.mu.Unlock()
			return SettingsChange{}, fmt.Errorf("save settings: %w", err)
		}
		_ = os.Chmod(s.path, 0o600)
	}
	s.saved, s.updatedAt = next, now
	// Notify under the lock so concurrent updates reach subscribers in order.
	for _, fn := range s.subs {
		fn(after)
	}
	s.mu.Unlock()
	return ch, nil
}
