package workerauth

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const goodToken = "0123456789abcdef0123456789abcdef"

// serve sends one request through Require (reading the token from the env now)
// and reports the answer and whether the wrapped handler ran.
func serve(t *testing.T, header string, set bool) (*httptest.ResponseRecorder, bool) {
	t.Helper()
	called := false
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	req := httptest.NewRequest(http.MethodPost, "/test-connection/", strings.NewReader(`{"host":"db.example.com"}`))
	if set {
		req.Header.Set(Header, header)
	}
	rec := httptest.NewRecorder()
	Require("/test-connection/", inner, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))).ServeHTTP(rec, req)
	return rec, called
}

// The worker side: only a request carrying the configured token reaches the
// handler; with no token configured nothing does.
func TestRequire(t *testing.T) {
	cases := []struct {
		name       string
		configured string
		sent       string
		send       bool
		wantStatus int
		wantCalled bool
		wantMsg    string
	}{
		{"right token", goodToken, goodToken, true, http.StatusOK, true, ""},
		{"no header", goodToken, "", false, http.StatusUnauthorized, false, MsgUnauthorized},
		{"empty header", goodToken, "", true, http.StatusUnauthorized, false, MsgUnauthorized},
		{"wrong token", goodToken, "0123456789abcdef0123456789abcdeX", true, http.StatusUnauthorized, false, MsgUnauthorized},
		{"prefix of the token", goodToken, goodToken[:10], true, http.StatusUnauthorized, false, MsgUnauthorized},
		{"token plus more", goodToken, goodToken + "x", true, http.StatusUnauthorized, false, MsgUnauthorized},
		{"bearer form is not accepted", goodToken, "Bearer " + goodToken, true, http.StatusUnauthorized, false, MsgUnauthorized},
		{"not configured, no header", "", "", false, http.StatusServiceUnavailable, false, MsgNotConfigured},
		{"not configured, empty header", "", "", true, http.StatusServiceUnavailable, false, MsgNotConfigured},
		{"not configured, whitespace only", "   ", "   ", true, http.StatusServiceUnavailable, false, MsgNotConfigured},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(EnvToken, tc.configured)
			rec, called := serve(t, tc.sent, tc.send)
			if rec.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			if called != tc.wantCalled {
				t.Errorf("handler called = %v, want %v", called, tc.wantCalled)
			}
			if tc.wantMsg != "" {
				var out map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
					t.Fatalf("refusal is not JSON: %q", rec.Body.String())
				}
				if out["ok"] != false || out["error"] != tc.wantMsg {
					t.Errorf("body = %v, want ok:false and %q", out, tc.wantMsg)
				}
				if strings.Contains(rec.Body.String(), goodToken) {
					t.Errorf("the refusal shows the token")
				}
				if rec.Header().Get("Access-Control-Allow-Origin") != "" {
					t.Errorf("the refusal sends CORS headers")
				}
			}
		})
	}
}

// docker-compose.yml's default token is in git: the API and the workers warn
// when they run with it, a worker once however many routes it registers.
// Run with -count=1: it reads docker-compose.yml.
func TestWarnIfDevToken(t *testing.T) {
	compose, err := os.ReadFile(filepath.Join("..", "..", "..", "docker-compose.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(compose), "${"+EnvToken+":-"+DevToken+"}") {
		t.Fatalf("docker-compose.yml's default for %s is not DevToken; keep the two in step", EnvToken)
	}

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	t.Setenv(EnvToken, goodToken)
	if WarnIfDevToken(logger) || logs.Len() != 0 {
		t.Fatalf("warned for a real token: %q", logs.String())
	}

	t.Setenv(EnvToken, DevToken)
	if !WarnIfDevToken(logger) || !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), EnvToken) {
		t.Fatalf("no warning for the dev token: %q", logs.String())
	}
	if strings.Contains(logs.String(), DevToken) {
		t.Errorf("the warning shows the token: %q", logs.String())
	}

	logs.Reset()
	devWarned = sync.Once{}
	t.Cleanup(func() { devWarned = sync.Once{} })
	for _, p := range []string{"/test-connection/", "/sample-data/", "/schema/"} {
		Require(p, http.NotFoundHandler(), logger)
	}
	if n := strings.Count(logs.String(), "dev value"); n != 1 {
		t.Errorf("a worker with three routes warned %d times, want once: %q", n, logs.String())
	}
}

// Without a token the worker says so in its log when the route is registered,
// naming the variable and the route.
func TestRequire_LogsWhenNotConfigured(t *testing.T) {
	t.Setenv(EnvToken, "")
	var logs bytes.Buffer
	Require("/sample-data/", http.NotFoundHandler(), slog.New(slog.NewTextHandler(&logs, nil)))
	if !strings.Contains(logs.String(), EnvToken) || !strings.Contains(logs.String(), "/sample-data/") {
		t.Errorf("log = %q, want the variable and the route", logs.String())
	}

	t.Setenv(EnvToken, goodToken)
	logs.Reset()
	Require("/sample-data/", http.NotFoundHandler(), slog.New(slog.NewTextHandler(&logs, nil)))
	if logs.Len() != 0 {
		t.Errorf("logged %q with a token configured", logs.String())
	}
}

// The API side: Set adds the token, and reports false (adding nothing) when
// there is none.
func TestSet(t *testing.T) {
	t.Setenv(EnvToken, goodToken)
	req := httptest.NewRequest(http.MethodPost, "/x", nil)
	if !Set(req) || req.Header.Get(Header) != goodToken {
		t.Fatalf("Set with a token: header %q", req.Header.Get(Header))
	}

	t.Setenv(EnvToken, "")
	req = httptest.NewRequest(http.MethodPost, "/x", nil)
	if Set(req) || req.Header.Get(Header) != "" {
		t.Fatalf("Set without a token must report false and set nothing")
	}
}

// registration matches a call that puts a handler on a worker's mux, with
// its first argument: the SDK's Register*HTTPHandler, or HandleFunc/Handle on
// a mux of the worker's own.
var registration = regexp.MustCompile(`\.(Register\w*HTTPHandler|HandleFunc|Handle)\(\s*([^,\n]+?)\s*,`)

// stringConst matches a string constant or variable with a literal value.
var stringConst = regexp.MustCompile(`(?m)^\s*(?:const\s+|var\s+)?(\w+)\s*(?:string\s*)?=\s*("(?:[^"\\]|\\.)*")`)

// editorPath matches the path of an editor endpoint, with or without the
// trailing slash or a deeper path.
var editorPath = regexp.MustCompile(`^/(test-connection|sample-data|schema)(/.*)?$`)

// editorEndpoints is how many editor routes the workers register today. A
// change on purpose updates it; a change that makes the scan miss routes
// fails here.
const editorEndpoints = 23

// TestEditorEndpointsAreTokenChecked reads every worker under src/cmd: each
// /test-connection, /sample-data and /schema route must be registered through
// RegisterInternalHTTPHandler, which puts it behind Require. A worker
// registering one with plain RegisterHTTPHandler, or on a mux of its own,
// would be reachable by any pod in the cluster again (#753). Run with
// -count=1: it reads repo files.
func TestEditorEndpointsAreTokenChecked(t *testing.T) {
	found, problems := scanEditorRoutes(t, filepath.Join("..", "..", "cmd"))
	for _, p := range problems {
		t.Error(p)
	}
	if found != editorEndpoints {
		t.Errorf("found %d editor endpoint registrations, want %d: update editorEndpoints if a route was added or removed on purpose, otherwise the scan no longer matches the code", found, editorEndpoints)
	}
}

// scanEditorRoutes walks root for non-test Go files and checks every handler
// registration. A pattern is a string literal or a constant from the same
// package; anything else cannot be checked and is reported.
func scanEditorRoutes(t *testing.T, root string) (found int, problems []string) {
	t.Helper()
	pkgs := map[string][]string{} // directory -> its non-test Go files
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
			pkgs[filepath.Dir(path)] = append(pkgs[filepath.Dir(path)], path)
		}
		return nil
	})
	if err != nil || len(pkgs) == 0 {
		t.Fatalf("no worker sources under %s (%v)", root, err)
	}
	for _, files := range pkgs {
		src := map[string]string{}
		consts := map[string]string{}
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			src[f] = string(b)
			for _, m := range stringConst.FindAllStringSubmatch(string(b), -1) {
				if v, err := strconv.Unquote(m[2]); err == nil {
					consts[m[1]] = v
				}
			}
		}
		for f, text := range src {
			for _, m := range registration.FindAllStringSubmatch(text, -1) {
				method, arg := m[1], m[2]
				pattern, ok := "", false
				if strings.HasPrefix(arg, `"`) {
					if v, err := strconv.Unquote(arg); err == nil {
						pattern, ok = v, true
					}
				} else {
					pattern, ok = consts[arg]
				}
				if !ok {
					problems = append(problems, fmt.Sprintf("%s: %s(%s, …): cannot tell which path this registers; use a string literal or constant", f, method, arg))
					continue
				}
				// A ServeMux pattern may start with a method and a host:
				// "POST example.com/schema/".
				if i := strings.LastIndex(pattern, " "); i >= 0 {
					pattern = pattern[i+1:]
				}
				if i := strings.Index(pattern, "/"); i > 0 {
					pattern = pattern[i:]
				}
				if !editorPath.MatchString(pattern) {
					continue
				}
				found++
				if method != "RegisterInternalHTTPHandler" {
					problems = append(problems, fmt.Sprintf("%s registers %s with %s; use RegisterInternalHTTPHandler so only the management API can call it", f, pattern, method))
				}
			}
		}
	}
	return found, problems
}

// The scan itself: a route on a mux of the worker's own, without the slash,
// through a constant, or in a subdirectory, is still found.
func TestScanEditorRoutes(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("a/main.go", `package main
const samplePath = "/sample-data/"
func f() {
	s.RegisterInternalHTTPHandler("/test-connection/", h)
	s.RegisterHTTPHandler("/sample-data", h)
	mux.HandleFunc("POST /schema/", h)
	s.RegisterHTTPHandler(samplePath, h)
	s.RegisterHTTPHandler("/events/", h)
}`)
	write("b/deeper/server.go", `package deeper
func g() { mux.Handle("/test-connection", h); s.RegisterHTTPHandler(prefix+"/x", h) }`)
	found, problems := scanEditorRoutes(t, dir)
	if found != 5 {
		t.Errorf("found %d editor routes, want 5", found)
	}
	if len(problems) != 5 {
		t.Errorf("problems = %d, want 5 (four unguarded routes and one unreadable pattern): %q", len(problems), problems)
	}
}
