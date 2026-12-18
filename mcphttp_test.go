package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The /mcp listener serves the minimum of the streamable HTTP transport: initialize, tools/list and tools/call
// over POST with a JSON reply, 202 for notifications, 405 for GET, a required Bearer token and an Origin check.
// Reads go through the same path list and size cap as the stdio server, and only GETs ever reach the app.
func TestMCPHTTP(t *testing.T) {
	db, err := openTestDB(t)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`INSERT INTO items(id) VALUES('item'); INSERT INTO accounts(id,item_id,name,guessed_type) VALUES('account','item','Northwind Checking','depository')`); err != nil {
		t.Fatal(err)
	}
	a := &app{db: db}
	var seen []string
	routes := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path)
		a.routes().ServeHTTP(w, r)
	})
	h := mcpHTTPHandler(routes, "tok-gateway", nil)
	post := func(body string, hdrs ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer tok-gateway")
		for i := 0; i+1 < len(hdrs); i += 2 {
			req.Header.Set(hdrs[i], hdrs[i+1])
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	result := func(rec *httptest.ResponseRecorder) map[string]any {
		t.Helper()
		var r struct {
			Result map[string]any `json:"result"`
			Error  map[string]any `json:"error"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &r) != nil {
			t.Fatalf("reply: %d %s", rec.Code, rec.Body)
		}
		return r.Result
	}

	// initialize, tools/list and a tools/call that reads /api/accounts.
	res := result(post(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`))
	if res["protocolVersion"] != "2025-06-18" {
		t.Fatalf("initialize: %v", res)
	}
	res = result(post(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	tools, _ := res["tools"].([]any)
	if len(tools) != 1 || tools[0].(map[string]any)["name"] != "get" {
		t.Fatalf("tools/list: %v", res)
	}
	text := func(res map[string]any) string {
		content, _ := res["content"].([]any)
		return content[0].(map[string]any)["text"].(string)
	}
	res = result(post(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"get","arguments":{"path":"/api/accounts"}}}`))
	if res["isError"] != false || !strings.Contains(text(res), "Northwind Checking") {
		t.Fatalf("tools/call: %v", res)
	}
	// A path outside mcpPaths is refused by the same check the stdio server makes.
	res = result(post(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"get","arguments":{"path":"/api/suggestions"}}}`))
	if res["isError"] != true || !strings.Contains(text(res), "not one of the read-only") {
		t.Fatalf("refused path: %v", res)
	}
	// Only the one allowed GET ever reaches the app: /api/suggestions is refused before the fetch happens.
	if len(seen) != 1 || seen[0] != "GET /api/accounts" {
		t.Fatalf("app saw: %v", seen)
	}
	// Notifications get no reply, just 202.
	if rec := post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("notification: %d", rec.Code)
	}
	// GET is refused (the ServeMux answers unmatched methods with 405).
	getRec := httptest.NewRecorder()
	getReq := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	getReq.Header.Set("Authorization", "Bearer tok-gateway")
	h.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /mcp: %d", getRec.Code)
	}
	// The main port has no /mcp route: the app's own mux refuses a POST there.
	mainRec := httptest.NewRecorder()
	a.routes().ServeHTTP(mainRec, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`)))
	if mainRec.Code == http.StatusOK || mainRec.Code == http.StatusAccepted {
		t.Fatalf("main port served /mcp: %d", mainRec.Code)
	}

	// A missing or wrong token is refused before anything runs.
	noTok := httptest.NewRecorder()
	h.ServeHTTP(noTok, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`)))
	badTok := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":5,"method":"initialize"}`))
	req.Header.Set("Authorization", "Bearer tok-wrong")
	h.ServeHTTP(badTok, req)
	if noTok.Code != http.StatusUnauthorized || badTok.Code != http.StatusUnauthorized {
		t.Fatalf("tokens: %d %d", noTok.Code, badTok.Code)
	}

	// A browser's Origin header is refused unless MCP_ORIGIN allows it.
	if rec := post(`{"jsonrpc":"2.0","id":6,"method":"initialize"}`, "Origin", "https://chat.example.com"); rec.Code != http.StatusForbidden {
		t.Fatalf("origin without allow-list: %d", rec.Code)
	}
	h2 := mcpHTTPHandler(routes, "tok-gateway", csvSet("https://chat.example.com", false))
	rec := httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"initialize"}`))
	req.Header.Set("Authorization", "Bearer tok-gateway")
	req.Header.Set("Origin", "https://chat.example.com")
	h2.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("allowed origin: %d %s", rec.Code, rec.Body)
	}

	// The listener is off unless MCP_ADDR is set, and refuses to start without MCP_TOKEN.
	t.Setenv("MCP_ADDR", "")
	t.Setenv("MCP_TOKEN", "")
	if srv, err := mcpHTTPServer(a); srv != nil || err != nil {
		t.Fatalf("MCP_ADDR unset: %v %v", srv, err)
	}
	t.Setenv("MCP_ADDR", "127.0.0.1:0")
	if _, err := mcpHTTPServer(a); err == nil || !strings.Contains(err.Error(), "MCP_TOKEN") {
		t.Fatalf("no token: %v", err)
	}
	t.Setenv("MCP_TOKEN", "tok-gateway")
	srv, err := mcpHTTPServer(a)
	if err != nil || srv == nil || srv.Addr != "127.0.0.1:0" {
		t.Fatalf("server: %v %v", srv, err)
	}
}
