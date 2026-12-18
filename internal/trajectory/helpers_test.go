package trajectory

import (
	"encoding/json"
	"testing"

	"loom/internal/settings"
)

// Copies of small helpers shared with the server package's tests (test
// helpers cannot be imported across packages).

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func patchJSON(t *testing.T, s *settings.SettingsStore, body string) (settings.SettingsChange, error) {
	t.Helper()
	var p settings.SettingsPatch
	if err := json.Unmarshal([]byte(body), &p); err != nil {
		t.Fatal(err)
	}
	return s.Update(p)
}
