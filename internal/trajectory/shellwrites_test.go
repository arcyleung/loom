package trajectory

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

func TestShellWrites(t *testing.T) {
	cases := []struct {
		cmd  string
		want []string
	}{
		{"echo hi > out.txt", []string{"out.txt"}},
		{"echo hi >out.txt 2>/dev/null", []string{"out.txt"}},
		{"make 2>err.log >> build.log", []string{"err.log", "build.log"}},
		{"cmd &> all.log; cmd 2>&1 | tee -a run.log other.log", []string{"all.log", "run.log", "other.log"}},
		{"cat > /tmp/run.sh <<'EOF'\n#!/bin/bash\necho > not-a-file\nEOF\nchmod +x /tmp/run.sh", []string{"/tmp/run.sh"}},
		{"cd /w/repo && sed -i 's/a/b/g' tests/a.py tests/b.py", []string{"/w/repo/tests/a.py", "/w/repo/tests/b.py"}},
		{"sed -i.bak -e 's/x/y/' -e 's/p/q/' conf.ini", []string{"conf.ini"}},
		{"sed -n '1,5p' file.py", nil},
		{"cd sub; cp ../a.txt b.txt; mv x.txt y/", []string{"sub/b.txt"}},
		{"install -m 755 tool /usr/local/bin/tool", []string{"/usr/local/bin/tool"}},
		{"cp -t dest a b", nil},
		{"touch -c a b", []string{"a", "b"}},
		{`echo "a > b" > 'my file.txt'`, []string{"my file.txt"}},
		{"cd $HOME && echo x > rel.txt; echo y > /abs.txt", []string{"/abs.txt"}},
		{"grep foo bar | wc -l > /dev/null", nil},
		{"python3 - <<'PY'\nopen('x.py','w').write('y')\nPY", nil},
		{"cat <<< \"hello\" > h.txt", []string{"h.txt"}},
		{"echo $X > $OUT", nil},
		{"FOO=1 sudo tee /etc/conf < src", []string{"/etc/conf"}},
		{"ls # > comment.txt", nil},
	}
	for _, c := range cases {
		if got := shellWrites(c.cmd); !reflect.DeepEqual(got, c.want) {
			t.Errorf("shellWrites(%q) = %q, want %q", c.cmd, got, c.want)
		}
	}
}

func TestMatchPathSuffixAndShellMention(t *testing.T) {
	cwd := "/w/seamstress"
	for _, c := range []struct {
		glob, target string
		want         bool
	}{
		{"webui/app.js", "/w/seamstress/webui/app.js", true},
		{"webui/app.js", "/w/seamstress/.claude/worktrees/resp/webui/app.js", true},
		{".claude/worktrees/arc/docs/D.md", "/w/seamstress/.claude/worktrees/arc/docs/D.md", true},
		{"webui/app.js", "/w/seamstress/webui/app.jsx", false},
		{"webui/app.js", "/w/seamstress/other/xwebui/app.js", false},
		{"/abs/webui/app.js", "/w/seamstress/abs/webui/app.js", false},
		{"$cwd/webui/app.js", "/w/seamstress/.claude/worktrees/resp/webui/app.js", false},
		{"docs/", "/w/seamstress/.claude/worktrees/x/docs/a/b.md", true},
	} {
		if got := matchPath(c.glob, c.target, cwd); got != c.want {
			t.Errorf("matchPath(%q, %q) = %v, want %v", c.glob, c.target, got, c.want)
		}
	}
	f := &turnFacts{CWD: cwd, Ended: "x", SeqEnd: 9, Effects: []effectFact{{Seq: 5, StepID: "s1", Kind: EffectExec, Target: "python3 - <<'PY'\np='tests/test_x.py'; open(p,'w')\nPY"}}}
	c := Contract{Scope: ScopeTurn, Kind: KindOutput}
	if v := evalClause(Clause{Kind: ClauseFileWritten, Str: "tests/test_x.py"}, newEvalScope(f, c)); v.Result != ResultUnknown || v.StepID != "s1" {
		t.Fatalf("mentioned write = %+v, want unknown", v)
	}
	if v := evalClause(Clause{Kind: ClauseFileWritten, Str: "tests/other.py"}, newEvalScope(f, c)); v.Result != ResultFail {
		t.Fatalf("unmentioned write = %+v, want fail", v)
	}
	if v := evalClause(Clause{Kind: ClauseFileWritten, Str: "tests/*.py"}, newEvalScope(f, c)); v.Result != ResultFail {
		t.Fatalf("glob write = %+v, want fail", v)
	}
}

func TestMigrateChecksBackfillsShellWrites(t *testing.T) {
	l := openTestLog(t)
	ctx := context.Background()
	now := time.Now().UTC()
	insertInboxTurn(t, l, "r1", "r1:t1", "agent-a", "done", now)
	if _, err := l.w.Exec(`UPDATE turns SET cwd = '/w/repo' WHERE turn_id = 'r1:t1'`); err != nil {
		t.Fatal(err)
	}
	ts := formatTS(now)
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := l.w.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(`INSERT INTO steps (step_id, turn_id, seq, ts, tool, target, ok) VALUES ('s1', 'r1:t1', 1, ?, 'Bash', 'cat > notes.md', 1), ('s2', 'r1:t1', 3, ?, 'Bash', 'false', 0)`, ts, ts)
	mustExec(`INSERT INTO effects (step_id, seq, ts, kind, target, detail) VALUES ('s1', 2, ?, 'exec', 'cat > notes.md <<EOF
x
EOF', '{"exit_code":0}'), ('s2', 4, ?, 'exec', 'echo > failed.md; false', '{"exit_code":1}')`, ts, ts)
	ct, err := l.CreateContract(ctx, ContractInput{Scope: ScopeTurn, ScopeRef: "r1:t1", Kind: KindOutput, Clause: json.RawMessage(`{"file_written": "notes.md"}`)}, HumanAuthor("t"))
	if err != nil {
		t.Fatal(err)
	}
	// Before the backfill the write is not observed, but the command names
	// the file: unknown rather than fail.
	if n := queryInt(t, l, `SELECT count(*) FROM checks WHERE contract_id = ? AND result = 'unknown'`, ct.ID); n != 1 {
		t.Fatalf("before migration, unknown rows = %d", n)
	}
	res, err := l.MigrateChecks(ctx)
	if err != nil || !res.Ran || res.ShellWrites != 1 || res.Turns != 1 {
		t.Fatalf("migrate = %+v %v", res, err)
	}
	if n := queryInt(t, l, `SELECT count(*) FROM effects WHERE kind = 'file_write' AND target = 'notes.md' AND seq = 2`); n != 1 {
		t.Fatalf("backfilled effects = %d", n)
	}
	if n := queryInt(t, l, `SELECT count(*) FROM effects WHERE target = 'failed.md'`); n != 0 {
		t.Fatalf("failed command backfilled: %d", n)
	}
	if n := queryInt(t, l, `SELECT count(*) FROM checks WHERE contract_id = ? AND result = 'pass'`, ct.ID); n != 1 {
		t.Fatalf("after migration, pass rows = %d", n)
	}
	if res, err := l.MigrateChecks(ctx); err != nil || res.Ran {
		t.Fatalf("second migrate = %+v %v", res, err)
	}
}
