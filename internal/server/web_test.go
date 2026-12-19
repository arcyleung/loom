package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestHTTPRootLoginFlow(t *testing.T) {
	for _, tc := range []struct {
		name, root, requestPrefix, publicPrefix string
	}{
		{"root deployment", "", "", ""},
		{"Funnel strips prefix", "/loom/", "", "/loom"},
		{"direct access", "/loom", "/loom", "/loom"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LOOM_HTTP_ROOT", tc.root)
			t.Setenv("LOOM_TOKEN", "test-token")
			srv, err := NewServer(nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			handler := srv.Handler()
			var session *http.Cookie
			request := func(method, route, body string, status int) *httptest.ResponseRecorder {
				t.Helper()
				r := httptest.NewRequest(method, tc.requestPrefix+route, strings.NewReader(body))
				if body != "" {
					r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				}
				if session != nil {
					r.AddCookie(session)
				}
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				if w.Code != status {
					t.Fatalf("%s %s returned %d, want %d", method, r.URL.Path, w.Code, status)
				}
				return w
			}
			home := "/"
			if tc.requestPrefix != "" {
				home = ""
			}
			checkLocation := func(w *httptest.ResponseRecorder, route string) {
				t.Helper()
				if got, want := w.Header().Get("Location"), tc.publicPrefix+route; got != want {
					t.Fatalf("Location = %q, want %q", got, want)
				}
			}

			checkLocation(request(http.MethodGet, home, "", http.StatusFound), "/login")
			login := request(http.MethodGet, "/login", "", http.StatusOK)
			if !strings.Contains(login.Body.String(), `<form method="post">`) {
				t.Fatal("login form should submit to the current path")
			}
			request(http.MethodGet, "/api/v1/notes", "", http.StatusUnauthorized)
			result := request(http.MethodPost, "/login", "token=test-token", http.StatusFound)
			checkLocation(result, "/")
			cookiePath := tc.publicPrefix
			if cookiePath == "" {
				cookiePath = "/"
			}
			cookies := result.Result().Cookies()
			if len(cookies) != 1 || cookies[0].Name != "loom_session" || cookies[0].Path != cookiePath {
				t.Fatal("login did not set a session cookie scoped to the public mount")
			}
			session = cookies[0]
			page := request(http.MethodGet, home, "", http.StatusOK).Body.String()
			for _, want := range []string{
				`<base href="` + tc.publicPrefix + `/">`,
				`src="static/xterm.js"`,
				`fetch('api/v1/sites')`,
				`new EventSource('api/v1/notes/events')`,
				`new URL('api/v1/terminal?'+query,document.baseURI)`,
			} {
				if !strings.Contains(page, want) {
					t.Errorf("dashboard is missing %s", want)
				}
			}
			request(http.MethodGet, "/static/xterm.js", "", http.StatusOK)
			request(http.MethodGet, "/api/v1/notes", "", http.StatusOK)
			logout := request(http.MethodPost, "/logout", "", http.StatusOK)
			cookies = logout.Result().Cookies()
			if len(cookies) != 1 || cookies[0].Name != session.Name || cookies[0].Path != cookiePath || cookies[0].MaxAge >= 0 {
				t.Fatal("logout did not clear the session cookie for the public mount")
			}
		})
	}
}

// TestIndexScriptParses syntax-checks the inline UI script with node, when
// node is installed, since the script is embedded in a Go string.
func TestIndexScriptParses(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	i := strings.Index(indexPage, "<script>") + len("<script>")
	j := i + strings.Index(indexPage[i:], "</script>")
	path := filepath.Join(t.TempDir(), "index.js")
	if err := os.WriteFile(path, []byte(indexPage[i:j]), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(node, "--check", path).CombinedOutput(); err != nil {
		t.Fatalf("inline script does not parse: %v\n%s", err, out)
	}
}
