package trajectory

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"loom/internal/settings"
)

type fakeNarrBackend struct {
	reply string
	calls int
	got   stenoRequest
}

func (f *fakeNarrBackend) name() string { return "fake" }
func (f *fakeNarrBackend) complete(_ context.Context, req stenoRequest) (stenoReply, error) {
	f.calls++
	f.got = req
	return stenoReply{Content: []byte(f.reply), TokensUsed: 1234}, nil
}

func TestNarratorCitesAndValidates(t *testing.T) {
	l := openTestLog(t)
	f := &epFixture{t: t, l: l}
	ctx := context.Background()
	base := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	f.turn("r", "r:t1", "agent-a", "/w", "main", "add retry to the client token=sk-abcdefghijklmnopqrstuvwx", "done", "Added retries.\n\nShould I push?", base, 10*time.Minute,
		"file_edit /w/client.go", "git_commit abc1234")
	f.fail("r:t1", "tests pass", "pytest exited 1")
	cfg := settings.StenoConfig{Host: "https://llm.example.invalid/v1", Key: "k", Model: "m1"}
	fake := &fakeNarrBackend{reply: `{"sentences":[
		{"text":"The agent added retries to the client.","evidence":["G","T1"]},
		{"text":"It committed the change and 1 check failed.","evidence":["M1","F1"]},
		{"text":"It made the client 40% faster.","evidence":["T1"]},
		{"text":"It was great work.","evidence":[]},
		{"text":"It touched an unknown fact.","evidence":["Z9"]}],
		"means":{"text":"The change is committed but a check fails.","evidence":["H","F1"]},
		"next":{"text":"Answer whether to push.","evidence":["Q"]}}`}
	n := NewNarrator(l, NarratorOptions{Config: func() settings.StenoConfig { return cfg }, Backend: func(settings.StenoConfig) stenoBackend { return fake }})

	// Off by default.
	if _, err := n.Narrate(ctx, "ep:r:t1", false); !errors.Is(err, ErrNarratorDisabled) {
		t.Fatalf("disabled narrate err = %v", err)
	}
	if st := n.Status(ctx); st.Enabled || !strings.Contains(st.Reason, "switched off") {
		t.Fatalf("status = %+v", st)
	}
	cfg.Narrator = true
	nar, err := n.Narrate(ctx, "ep:r:t1", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(nar.Sentences) != 2 || nar.Dropped != 3 {
		t.Fatalf("sentences = %+v dropped = %d", nar.Sentences, nar.Dropped)
	}
	if ev := nar.Sentences[0].Evidence; len(ev) != 2 || ev[1].TurnID != "r:t1" || ev[1].Kind != "turn" {
		t.Fatalf("evidence = %+v", ev)
	}
	if nar.Means == nil || nar.Next == nil || nar.Next.Evidence[0].ID != "Q" || nar.Model != "m1" || nar.Tokens != 1234 {
		t.Fatalf("means/next/meta = %+v %+v %+v", nar.Means, nar.Next, nar)
	}
	if strings.Contains(fake.got.User, "sk-abcdefghijklmnopqrstuvwx") || !strings.Contains(fake.got.User, "[T1]") || !strings.Contains(fake.got.User, "Should I push?") {
		t.Fatalf("facts sent = %s", fake.got.User)
	}
	// Cached: no second call; attached to the episode and fresh.
	if _, err := n.Narrate(ctx, "ep:r:t1", false); err != nil || fake.calls != 1 {
		t.Fatalf("cached narrate calls=%d err=%v", fake.calls, err)
	}
	page, _ := l.ListEpisodes(ctx, EpisodeQuery{Since: base.Add(-time.Hour)})
	if err := l.AttachNarrations(ctx, page.Episodes); err != nil || page.Episodes[0].Narration == nil || page.Episodes[0].Narration.Stale {
		t.Fatalf("attached = %+v %v", page.Episodes[0].Narration, err)
	}
	// A new turn makes it stale; force regenerates.
	f.turn("r", "r:t2", "agent-a", "/w", "main", "push it", "done", "Pushed.", base.Add(12*time.Minute), time.Minute, "git_push origin main")
	page, _ = l.ListEpisodes(ctx, EpisodeQuery{Since: base.Add(-time.Hour)})
	_ = l.AttachNarrations(ctx, page.Episodes)
	if page.Episodes[0].Narration == nil || !page.Episodes[0].Narration.Stale {
		t.Fatalf("expected stale narration: %+v", page.Episodes[0].Narration)
	}
	if _, err := n.Narrate(ctx, "ep:r:t1", false); err != nil || fake.calls != 2 {
		t.Fatalf("stale narrate calls=%d err=%v", fake.calls, err)
	}
	// Budget.
	cfg.NarratorDailyTokens = 1000
	if _, err := n.Narrate(ctx, "ep:r:t1", true); !errors.Is(err, ErrNarratorBudget) {
		t.Fatalf("budget err = %v", err)
	}
	if _, err := n.Narrate(ctx, "ep:missing", true); !errors.Is(err, ErrEpisodeNotFound) {
		t.Fatalf("missing err = %v", err)
	}
}

func TestDigest(t *testing.T) {
	l := openTestLog(t)
	f := &epFixture{t: t, l: l}
	ctx := context.Background()
	base := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	f.turn("ra", "ra:t1", "agent-a", "/w", "main", "fix login", "done", "Fixed.\n\nShall I deploy?", base, 5*time.Minute, "file_edit /w/login.go")
	f.turn("rb", "rb:t1", "agent-b", "/w", "main", "tidy docs", "done", "Tidied.", base, 5*time.Minute, "file_edit /w/README.md", "git_commit 1234567")
	text, n, err := l.Digest(ctx, base.Add(-time.Minute))
	if err != nil || n != 2 {
		t.Fatalf("digest n=%d err=%v", n, err)
	}
	wi, di := strings.Index(text, "## Waiting for you"), strings.Index(text, "## Done")
	if wi < 0 || di < 0 || wi > di || !strings.Contains(text, "asks: Shall I deploy?") || !strings.Contains(text, `goal: "tidy docs"`) || !strings.Contains(text, "turns ra:t1") {
		t.Fatalf("digest = %s", text)
	}
	if text, n, _ := l.Digest(ctx, time.Now().Add(time.Hour)); n != 0 || !strings.Contains(text, "Nothing changed.") {
		t.Fatalf("empty digest = %d %s", n, text)
	}
}
