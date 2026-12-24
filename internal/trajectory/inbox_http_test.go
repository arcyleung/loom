package trajectory_test

import (
	"context"
	"loom/internal/trajectory"
	"net/http"
	"testing"
)

func TestInboxHTTP(t *testing.T) {
	s, h := liveLayoutServer(t)
	ing, runner, st := trajectory.CheckerIngest(t, s.Events)
	runner.Append(trajectory.CheckerPath, trajectory.WriteTurn(1, "add a serve script", "/w/sdxl/serve.sh", "make"))
	runner.Append(trajectory.CheckerPath, trajectory.WriteTurn(2, "document it", "/w/sdxl/README.md", "true"))
	if err := ing.ScanSite(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	items := func(body map[string]any) []map[string]any {
		raw, _ := body["items"].([]any)
		out := make([]map[string]any, 0, len(raw))
		for _, it := range raw {
			out = append(out, it.(map[string]any))
		}
		return out
	}
	// The fixture turns ended long before the initial 24h window: read.
	code, body := doJSON(t, h, http.MethodGet, "/api/v1/inbox", "")
	all := items(body)
	if code != 200 || body["unread"] != float64(0) || len(all) != 2 || all[0]["read"] != true {
		t.Fatalf("initial: %d %v", code, body)
	}
	ids := `"` + all[0]["turn_id"].(string) + `","` + all[1]["turn_id"].(string) + `"`
	if code, body := doJSON(t, h, http.MethodPost, "/api/v1/inbox", `{"action":"unread","turn_ids":[`+ids+`]}`); code != 200 || body["changed"] != float64(2) {
		t.Fatalf("mark both unread: %d %v", code, body)
	}
	code, body = doJSON(t, h, http.MethodGet, "/api/v1/inbox?filter=unread", "")
	list := items(body)
	if code != 200 || body["schema"] != "loom.inbox.v1" || body["unread"] != float64(2) || len(list) != 2 {
		t.Fatalf("unread: %d %v", code, body)
	}
	first := list[0]
	if first["title"] != "document it" || first["read"] != false || first["kind"] != "turn_ended" || first["ended"] == nil {
		t.Fatalf("newest item = %v", first)
	}
	id := first["turn_id"].(string)
	if code, body := doJSON(t, h, http.MethodPost, "/api/v1/inbox", `{"action":"read","turn_ids":["`+id+`"]}`); code != 200 || body["changed"] != float64(1) {
		t.Fatalf("mark read: %d %v", code, body)
	}
	_, body = doJSON(t, h, http.MethodGet, "/api/v1/inbox?filter=unread", "")
	if body["unread"] != float64(1) || len(items(body)) != 1 {
		t.Fatalf("after read: %v", body)
	}
	_, body = doJSON(t, h, http.MethodGet, "/api/v1/inbox?filter=all&limit=1", "")
	if l := items(body); len(l) != 1 || l[0]["read"] != true || body["more"] != true {
		t.Fatalf("all page: %v", body)
	}
	if code, _ := doJSON(t, h, http.MethodPost, "/api/v1/inbox", `{"action":"unread","turn_ids":["`+id+`"]}`); code != 200 {
		t.Fatalf("mark unread: %d", code)
	}
	if code, _ := doJSON(t, h, http.MethodPost, "/api/v1/inbox", `{"action":"read_all"}`); code != 200 {
		t.Fatalf("read_all: %d", code)
	}
	if _, body = doJSON(t, h, http.MethodGet, "/api/v1/inbox?filter=unread", ""); body["unread"] != float64(0) || len(items(body)) != 0 {
		t.Fatalf("after read_all: %v", body)
	}
	for _, bad := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/v1/inbox?filter=new", ""},
		{http.MethodGet, "/api/v1/inbox?before=yesterday", ""},
		{http.MethodPost, "/api/v1/inbox", `{"action":"archive"}`},
		{http.MethodPost, "/api/v1/inbox", `{"action":"read","turn_ids":[]}`},
		{http.MethodPost, "/api/v1/inbox", `{"action":"read","extra":1}`},
	} {
		if code, _ := doJSON(t, h, bad.method, bad.path, bad.body); code != 400 {
			t.Errorf("%s %s %s: %d, want 400", bad.method, bad.path, bad.body, code)
		}
	}
}
