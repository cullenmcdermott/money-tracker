package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The MCP server signs in through the real auth handler's /mcp/login, then reads /api/* with the read-only token.
func TestMCP(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	e := setup(t, nil)
	srv := httptest.NewServer(e.b.h)
	t.Cleanup(srv.Close)

	fresh := &browser{h: e.b.h, cookies: map[string]*http.Cookie{}}
	if rec := fresh.do("GET", "/mcp/login?port=1&state=s"); rec.Code != 302 || rec.Header().Get("Location") != "/auth/login?return=%2Fmcp%2Flogin%3Fport%3D1%26state%3Ds" {
		t.Fatalf("signed-out /mcp/login: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	e.login(t, "/", nil)
	if rec := e.b.do("GET", "/mcp/login?port=x&state=s"); rec.Code != 400 {
		t.Fatalf("bad port: %d", rec.Code)
	}

	browsed := 0
	t.Cleanup(func(u func(string)) func() { return func() { openBrowser = u } }(openBrowser))
	openBrowser = func(u string) { // the signed-in browser follows /mcp/login's redirect to the loopback listener
		browsed++
		loc, _ := url.Parse(u)
		rec := e.b.do("GET", loc.RequestURI())
		resp, err := http.Get(rec.Header().Get("Location"))
		if err != nil || resp.StatusCode != 200 {
			t.Errorf("callback: %v %v", err, resp)
		}
	}
	lines := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"get","arguments":{"path":"/api/accounts"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"get","arguments":{"path":"https://evil.example/api/x"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"nope"}`,
	}
	var out bytes.Buffer
	if code := runMCP([]string{srv.URL}, strings.NewReader(strings.Join(lines, "\n")), &out, io.Discard); code != 0 {
		t.Fatalf("exit %d", code)
	}
	var resps []map[string]any
	for dec := json.NewDecoder(&out); dec.More(); {
		var r map[string]any
		if err := dec.Decode(&r); err != nil {
			t.Fatal(err)
		}
		resps = append(resps, r)
	}
	text := func(r map[string]any) string {
		return r["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	}
	if len(resps) != 5 || resps[0]["result"].(map[string]any)["protocolVersion"] != "2025-06-18" ||
		!strings.Contains(text(resps[2]), "app") || resps[2]["result"].(map[string]any)["isError"] != false ||
		!strings.Contains(text(resps[3]), "must start with /api/") || resps[4]["error"] == nil || browsed != 1 {
		t.Fatalf("browsed %d, responses %v", browsed, resps)
	}

	// A second run reuses the cached token without the browser.
	out.Reset()
	runMCP([]string{srv.URL}, strings.NewReader(lines[3]), &out, io.Discard)
	if browsed != 1 || !strings.Contains(out.String(), `"isError":false`) {
		t.Fatalf("cached token not used: %d %s", browsed, out.String())
	}

	dir, _ := os.UserConfigDir()
	b, err := os.ReadFile(filepath.Join(dir, "money-tracker", "mcp-token.json"))
	var c struct{ Token string }
	if err != nil || json.Unmarshal(b, &c) != nil || c.Token == "" {
		t.Fatalf("token cache: %v %s", err, b)
	}
	anon := &browser{h: e.b.h, cookies: map[string]*http.Cookie{}}
	bearer := []string{"Authorization", "Bearer " + c.Token}
	if rec := anon.do("GET", "/api/accounts", bearer...); rec.Code != 200 {
		t.Fatalf("bearer GET: %d", rec.Code)
	}
	if rec := anon.do("POST", "/api/accounts", append(bearer, "Content-Type", "application/json")...); rec.Code != 401 {
		t.Fatalf("bearer must be read-only: %d", rec.Code)
	}
	if rec := anon.do("GET", "/", bearer...); rec.Code != 302 {
		t.Fatalf("bearer must only reach /api/: %d", rec.Code)
	}
	anon.cookies[sessionCookie] = &http.Cookie{Name: sessionCookie, Value: c.Token}
	if rec := anon.do("GET", "/api/accounts"); rec.Code != 401 {
		t.Fatalf("token worked as a session cookie: %d", rec.Code)
	}
	e.a.now = func() time.Time { return time.Now().Add(sessionTTL + time.Hour) }
	if rec := (&browser{h: e.b.h, cookies: map[string]*http.Cookie{}}).do("GET", "/api/accounts", bearer...); rec.Code != 401 {
		t.Fatalf("expired token accepted: %d", rec.Code)
	}
}

// The read-only MCP token is accepted only for the paths mcpGetDoc lists; anything else, including path tricks,
// is refused with 403. A signed-in browser session is unaffected.
func TestMCPTokenPaths(t *testing.T) {
	e := setup(t, nil)
	e.login(t, "/", nil)
	tok := e.a.seal(mcpToken, session{Sub: "u1", Email: "me@example.com", Exp: time.Now().Add(time.Hour).Unix()})
	bearer := []string{"Authorization", "Bearer " + tok}
	anon := &browser{h: e.b.h, cookies: map[string]*http.Cookie{}}
	if rec := anon.do("GET", "/api/accounts", bearer...); rec.Code != 200 {
		t.Fatalf("token on an allowed path: %d", rec.Code)
	}
	for _, p := range []string{"/api/suggestions", "/api/accounts/../suggestions", "/api/./suggestions", "/api%2Faccounts%2F..%2Fsuggestions", "/api/transactions/../suggestions"} {
		if rec := anon.do("GET", p, bearer...); rec.Code != 403 {
			t.Fatalf("token on %s: %d, want 403", p, rec.Code)
		}
	}
	if rec := e.b.do("GET", "/api/suggestions"); rec.Code != 200 {
		t.Fatalf("browser session on /api/suggestions: %d", rec.Code)
	}
}

// get() checks the same path list before sending, reduces /api/networth to month ends and /api/plan to no yearly
// table unless asked otherwise, and caps a result at 40,000 characters.
func TestMCPGetShaping(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/networth":
			io.WriteString(w, `[{"date":"2026-08-01","total":100},{"date":"2026-08-31","total":200},{"date":"2026-09-02","total":300},{"date":"2026-09-15","total":400}]`)
		case "/api/plan":
			io.WriteString(w, `{"projection":{"years":[{"year":2026}],"chance":0.5},"data_projection":{"years":[{"year":2026}]}}`)
		case "/api/categories":
			io.WriteString(w, strings.Repeat("x", 50000))
		}
	}))
	t.Cleanup(srv.Close)
	base, _ := url.Parse(srv.URL)
	m := &mcpClient{base: base}
	if _, err := m.get("/api/suggestions"); err == nil || !strings.Contains(err.Error(), "not one of the read-only") {
		t.Fatalf("suggestions: %v", err)
	}
	text, err := m.get("/api/networth")
	if err != nil || !strings.Contains(text, "2026-08-31") || !strings.Contains(text, "2026-09-15") || strings.Contains(text, "2026-08-01") || strings.Contains(text, "2026-09-02") {
		t.Fatalf("month ends: %v %q", err, text)
	}
	if text, err = m.get("/api/networth?daily=1"); err != nil || strings.Count(text, "2026-") != 4 {
		t.Fatalf("daily: %v %q", err, text)
	}
	if text, err = m.get("/api/plan"); err != nil || strings.Contains(text, "years") || !strings.Contains(text, "chance") {
		t.Fatalf("plan: %v %q", err, text)
	}
	if text, err = m.get("/api/plan?years=1"); err != nil || !strings.Contains(text, "years") {
		t.Fatalf("plan years: %v %q", err, text)
	}
	if text, err = m.get("/api/categories"); err != nil || len(text) > mcpMaxResult+120 || !strings.Contains(text, "truncated") || !strings.Contains(text, "narrower") {
		t.Fatalf("cap: %v len %d", err, len(text))
	}
}
