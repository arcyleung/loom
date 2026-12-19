package trajectory

import "testing"

// Grok and agy sessions yield the same turns, steps and effects, however the
// transcript is split across scans.
func TestParseGrokAndAgy(t *testing.T) {
	for _, agent := range []string{"grok", "agy"} {
		for _, maxBytes := range []int64{1 << 20, 700} {
			l, _, _, _, run := ingestFixture(t, agent+"_session.jsonl", agent, maxBytes, nil)
			count := func(q string) int64 { return queryInt(t, l, q, run) }
			checks := map[string]struct {
				query string
				want  int64
			}{
				"turns":       {`SELECT count(*) FROM turns WHERE run_id = ?`, 2},
				"done turn":   {`SELECT count(*) FROM turns WHERE run_id = ? AND outcome = 'done' AND prompt = 'write ok to out.txt and commit'`, map[string]int64{"grok": 1, "agy": 1}[agent]},
				"second turn": {`SELECT count(*) FROM turns WHERE run_id = ? AND outcome = '` + map[string]string{"grok": "interrupted", "agy": "done"}[agent] + `'`, map[string]int64{"grok": 1, "agy": 2}[agent]},
				"steps":       {`SELECT count(*) FROM steps s JOIN turns t ON t.turn_id = s.turn_id WHERE t.run_id = ?`, 3},
				"failed step": {`SELECT count(*) FROM steps s JOIN turns t ON t.turn_id = s.turn_id WHERE t.run_id = ? AND s.ok = 0 AND s.exit_code = 1`, 1},
				"file write":  {`SELECT count(*) FROM effects e JOIN steps s ON s.step_id = e.step_id JOIN turns t ON t.turn_id = s.turn_id WHERE t.run_id = ? AND e.kind = 'file_write' AND e.target = '/work/out.txt'`, 1},
				"commit":      {`SELECT count(*) FROM effects e JOIN steps s ON s.step_id = e.step_id JOIN turns t ON t.turn_id = s.turn_id WHERE t.run_id = ? AND e.kind = 'git_commit' AND e.target = '1a2b3c4'`, 1},
			}
			for name, c := range checks {
				if got := count(c.query); got != c.want {
					t.Errorf("%s (cap %d): %s = %d, want %d", agent, maxBytes, name, got, c.want)
				}
			}
			assertNotInDB(t, l, "SECRET-BODY")
		}
	}
}
