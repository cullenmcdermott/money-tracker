package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

const testJevKey = "jev-secret-key-123"

// fakeJev records every request body and answers each question by looking at the sent name.
type fakeJev struct {
	mu     sync.Mutex
	bodies [][]byte
	auth   []string
	status int                                       // 0 = 200
	answer func(kind, name string) (string, float64) // choice, confidence; "" = leave the question unanswered
	server *httptest.Server
}

func newFakeJev(t *testing.T, answer func(kind, name string) (string, float64)) *fakeJev {
	f := &fakeJev{answer: answer}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := new(bytes.Buffer)
		buf.ReadFrom(r.Body)
		f.mu.Lock()
		f.bodies = append(f.bodies, buf.Bytes())
		f.auth = append(f.auth, r.Header.Get("Authorization"))
		status := f.status
		f.mu.Unlock()
		if status != 0 {
			http.Error(w, "boom "+testJevKey, status)
			return
		}
		var req struct {
			State     map[string]json.RawMessage `json:"state"`
			Questions map[string]jevQuestion     `json:"questions"`
		}
		if err := json.Unmarshal(buf.Bytes(), &req); err != nil {
			t.Errorf("bad request body: %v", err)
		}
		items := map[string]map[string]map[string]any{} // kind (merchants, accounts) -> question id -> fields; household is context only
		for kind, raw := range req.State {
			if kind == "household" {
				continue
			}
			var m map[string]map[string]any
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Errorf("state %s: %v", kind, err)
			}
			items[kind] = m
		}
		answers := map[string]any{}
		for id, q := range req.Questions {
			for kind, byID := range items {
				name, _ := byID[id]["name"].(string)
				if d, ok := byID[id]["description"].(string); ok { // alert triage sends no name
					name = d
				}
				choice, conf := f.answer(kind, name)
				if choice == "" {
					continue
				}
				probs := map[string]float64{}
				for k := range q.Criteria {
					probs[k] = 0
				}
				probs[choice] = 1
				answers[id] = map[string]any{"type": "choice", "choice": choice, "confidence": conf, "probabilities": probs}
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"model": "jev-latest", "answers": answers,
			"usage": map[string]int{"input_tokens": 100 * len(req.Questions), "output_tokens": 5 * len(req.Questions)}})
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeJev) client() *jevClient {
	return &jevClient{key: testJevKey, url: f.server.URL, model: "jev-latest", minConfidence: 0.5, http: &http.Client{Timeout: 5 * time.Second}}
}

func (f *fakeJev) requests() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.bodies)
}

// waitFor blocks until fake Jev has received at least n requests, for the background re-ask after "Ask Jev again".
func (f *fakeJev) waitFor(t *testing.T, n int) {
	t.Helper()
	for i := 0; i < 200 && f.requests() < n; i++ {
		time.Sleep(25 * time.Millisecond)
	}
	if f.requests() < n {
		t.Fatalf("Jev received %d of %d requests", f.requests(), n)
	}
}

func captureLog(t *testing.T) *bytes.Buffer {
	buf := new(bytes.Buffer)
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return buf
}

func TestJevSuggestionsShapeMappingThresholdAndLocalFirst(t *testing.T) {
	fake := newFakeJev(t, func(_, name string) (string, float64) {
		switch name {
		case "Acme Widgets":
			return "Shopping", 0.9
		case "Foo Bar":
			return "Dining", 0.3 // below the default 0.5
		}
		return "", 0
	})
	a := categoryApp(t)
	a.jev = fake.client()
	a.jev.usage, a.jev.priceIn, a.jev.priceOut = a.db, 2, 10 // $ per million tokens (overriding the defaults)
	a.addTx(t, "k1", "KING SOOPERS #1", -1000)               // local keyword source answers this
	a.addTx(t, "j1", "ACME WIDGETS 55", -2500)
	a.addTx(t, "j2", "ACME WIDGETS 56", -3500)
	a.addTx(t, "f1", "FOO BAR", -100)
	a.addTx(t, "z1", "ZZZ UNKNOWN LLC", -100) // Jev has no answer

	a.jevMerchants(context.Background()) // the sync's step does the asking; a GET only reads
	var list []map[string]any
	a.call(t, "GET", "/api/suggestions", nil, 200, &list)
	got := map[string]map[string]any{}
	for _, s := range list {
		got[s["merchant"].(string)] = s
	}
	if s := got["king soopers"]; s == nil || s["source"] != "keyword" {
		t.Errorf("king soopers = %v", s)
	}
	acme := got["acme widgets"]
	if acme == nil || acme["category"] != "Shopping" || acme["source"] != "jev" || acme["confidence"] != 0.9 {
		t.Fatalf("acme = %v", acme)
	}
	if _, ok := acme["probabilities"]; ok {
		t.Errorf("probabilities must stay out of the GET response: %v", acme)
	}
	var probs map[string]float64
	var saved []byte
	if err := a.db.QueryRow(`SELECT probabilities FROM jev_suggestions WHERE merchant_key='acme widgets'`).Scan(&saved); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(saved, &probs); err != nil || probs["Shopping"] != 1.0 {
		t.Errorf("saved probabilities not mapped: %s (%v)", saved, err)
	}
	if s := got["foo bar"]; s == nil || s["category"] != "Dining" || s["reason"] != "Jev's best guess, low confidence" {
		t.Errorf("low-confidence Jev answer should be a marked guess: %v", s)
	}
	if _, ok := got["zzz unknown llc"]; ok {
		t.Error("unanswered merchant was suggested")
	}

	if fake.requests() != 1 {
		t.Fatalf("want one batched request, got %d", fake.requests())
	}
	if fake.auth[0] != "Bearer "+testJevKey {
		t.Errorf("auth header = %q", fake.auth[0])
	}
	body := string(fake.bodies[0])
	if strings.Contains(body, "KING SOOPERS") || strings.Contains(strings.ToLower(body), "king soopers") {
		t.Errorf("Jev received a merchant the local sources answered: %s", body)
	}
	if strings.Contains(body, testJevKey) {
		t.Error("key in request body")
	}
	var req struct {
		Model     string                    `json:"model"`
		State     map[string]map[string]any `json:"state"`
		Questions map[string]jevQuestion    `json:"questions"`
	}
	if err := json.Unmarshal(fake.bodies[0], &req); err != nil {
		t.Fatal(err)
	}
	if req.Model != "jev-latest" || len(req.Questions) != 3 || len(req.State) != 1 || len(req.State["merchants"]) != 3 {
		t.Fatalf("request shape: %s", body)
	}
	for id, q := range req.Questions {
		if q.Type != "choice" || q.Instructions == "" || len(q.Criteria) != len(defaultCategories) {
			t.Errorf("question %s = %+v", id, q)
		}
		for _, c := range defaultCategories {
			if q.Criteria[c] != categoryDescriptions[c] {
				t.Errorf("criteria[%s] = %q", c, q.Criteria[c])
			}
		}
	}
	// Only these fields per merchant; the amount is the typical one (-25.00 for acme's two rows... total -6000/2 = -30.00).
	allowed := map[string]bool{"name": true, "bank_descriptions": true, "typical_amount": true, "kind": true, "charges": true, "typical_days_between_charges": true}
	for id, m := range req.State["merchants"] {
		for k := range m.(map[string]any) {
			if !allowed[k] {
				t.Errorf("merchant %s sends disallowed field %q", id, k)
			}
		}
		if mm := m.(map[string]any); mm["name"] == "Acme Widgets" && (mm["typical_amount"] != -30.0 || mm["kind"] != "spending") {
			t.Errorf("acme = %v", m)
		}
	}
	for _, banned := range []string{"account", "balance", "\"id\"", "date", "k1", "sf:"} {
		if strings.Contains(strings.ToLower(body), banned) {
			t.Errorf("request body mentions %q: %s", banned, body)
		}
	}

	// Usage: the one request (3 questions) is recorded, with the estimated cost.
	var cfg struct {
		Usage map[string]map[string]float64 `json:"jev_usage"`
	}
	a.call(t, "GET", "/api/config", nil, 200, &cfg)
	if u := cfg.Usage["last_30_days"]; u["requests"] != 1 || u["input_tokens"] != 300 || u["output_tokens"] != 15 || u["cost"] != (300*2+15*10)/1e6 {
		t.Errorf("jev usage = %v", cfg.Usage)
	}

	// Saved: a GET only reads, so it asks Jev nothing, not even about merchants it had no confident answer for.
	a.call(t, "GET", "/api/suggestions", nil, 200, &list)
	if fake.requests() != 1 || len(list) != 3 {
		t.Fatalf("second load: %d Jev requests, suggestions %v", fake.requests(), list)
	}
	// Asking again forgets the saved answers of merchants still uncategorized, and the user's own categories are offered by name.
	if _, err := a.db.Exec(`UPDATE transactions SET user_category='Gardening' WHERE name='KING SOOPERS #1'`); err != nil {
		t.Fatal(err)
	}
	a.jev.home = "Denver, Colorado"
	var cleared map[string]int
	a.call(t, "DELETE", "/api/suggestions/jev", nil, 200, &cleared)
	if cleared["cleared"] != 3 {
		t.Errorf("cleared = %v", cleared)
	}
	fake.waitFor(t, 2) // the re-ask runs in the background
	a.call(t, "GET", "/api/suggestions", nil, 200, &list)
	if fake.requests() != 2 {
		t.Fatalf("after asking again: %d Jev requests", fake.requests())
	}
	if err := json.Unmarshal(fake.bodies[1], &req); err != nil {
		t.Fatal(err)
	}
	for id, q := range req.Questions {
		if q.Criteria["Gardening"] != "Gardening" || q.Criteria["Dining"] != categoryDescriptions["Dining"] {
			t.Errorf("question %s criteria = %v", id, q.Criteria)
		}
	}
	// Household context: the home location and the user's own categorized merchants, names and categories only.
	var ctxBody struct {
		State struct {
			Household map[string]json.RawMessage `json:"household"`
			Merchants map[string]map[string]any  `json:"merchants"`
		} `json:"state"`
	}
	if err := json.Unmarshal(fake.bodies[1], &ctxBody); err != nil {
		t.Fatal(err)
	}
	h := ctxBody.State.Household
	if string(h["home"]) != `"Denver, Colorado"` || string(h["examples"]) != `[{"category":"Gardening","merchant":"King Soopers"}]` || len(h) != 2 {
		t.Errorf("household = %s", fake.bodies[1])
	}
	for id, m := range ctxBody.State.Merchants {
		if m["name"] == "Acme Widgets" && m["charges"] != 2.0 {
			t.Errorf("merchant %s = %v", id, m)
		}
	}
}

func TestJevIncomeKindAndMinConfidenceEnv(t *testing.T) {
	fake := newFakeJev(t, func(_, name string) (string, float64) { return "Income", 0.6 })
	a := categoryApp(t)
	a.jev = fake.client()
	a.addTx(t, "p1", "ACME PAYROLL", 300000)
	a.jevMerchants(context.Background())
	if s := a.suggestions(t)["acme payroll"]; s.Source != "jev" || s.Category != "Income" {
		t.Errorf("payroll = %+v", s)
	}
	if !strings.Contains(string(fake.bodies[0]), `"kind":"income"`) {
		t.Errorf("kind not income: %s", fake.bodies[0])
	}
	t.Setenv("JEV_API_KEY", "k")
	t.Setenv("JEV_MIN_CONFIDENCE", "0.8")
	if j := newJevFromEnv(); j.minConfidence != 0.8 || j.model != "jev-latest" || j.url != jevDefaultURL {
		t.Errorf("env config = %+v", j)
	}
	t.Setenv("JEV_MIN_CONFIDENCE", "junk")
	if j := newJevFromEnv(); j.minConfidence != 0.5 {
		t.Errorf("default threshold = %v", j.minConfidence)
	}
	t.Setenv("JEV_API_KEY", "")
	if newJevFromEnv() != nil {
		t.Error("Jev enabled without a key")
	}
}

func TestJevErrorAndTimeoutFallThrough(t *testing.T) {
	logs := captureLog(t)
	fake := newFakeJev(t, func(_, _ string) (string, float64) { return "Shopping", 0.9 })
	fake.status = 500
	a := categoryApp(t)
	a.jev = fake.client()
	a.addTx(t, "k1", "KING SOOPERS #1", -1000)
	a.addTx(t, "j1", "ACME WIDGETS", -2500)
	a.jevMerchants(context.Background()) // the ask fails on its own; the local sources still answer
	got := a.suggestions(t)
	if got["king soopers"].Source != "keyword" {
		t.Errorf("local suggestions broken by a Jev error: %+v", got)
	}
	if _, ok := got["acme widgets"]; ok {
		t.Error("suggestion from a failed Jev call")
	}
	if !strings.Contains(logs.String(), "jev suggestions: jev returned HTTP 500") {
		t.Errorf("log = %q", logs.String())
	}

	// Timeout, with the key embedded in the URL so a leaky error message would show it.
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { time.Sleep(300 * time.Millisecond) }))
	defer slow.Close()
	a.jev = &jevClient{key: testJevKey, url: slow.URL + "/?k=" + testJevKey, model: "jev-latest", minConfidence: 0.5, http: &http.Client{Timeout: 50 * time.Millisecond}}
	a.jevMerchants(context.Background())
	if got := a.suggestions(t); got["king soopers"].Source != "keyword" {
		t.Errorf("timeout broke local suggestions: %+v", got)
	}
	if !strings.Contains(logs.String(), "jev suggestions: jev request failed") || !strings.Contains(logs.String(), "[redacted]") {
		t.Errorf("log = %q", logs.String())
	}
	if strings.Contains(logs.String(), testJevKey) {
		t.Errorf("API key leaked into logs: %q", logs.String())
	}
	_, err := jevSource{a.jev, a.db}.Suggest(context.Background(), []MerchantSample{{Key: "x", Display: "X"}}, categoryChoices(defaultCategories))
	if err == nil || strings.Contains(err.Error(), testJevKey) {
		t.Errorf("error = %v", err)
	}
}

func (a *app) acct(t *testing.T, id string) (guess string, confident bool, user string) {
	t.Helper()
	if err := a.db.QueryRow(`SELECT guessed_type,guess_confident,user_type FROM accounts WHERE id=$1`, id).Scan(&guess, &confident, &user); err != nil {
		t.Fatal(err)
	}
	return
}

func TestJevAccountTypes(t *testing.T) {
	logs := captureLog(t)
	fake := newFakeJev(t, func(_, name string) (string, float64) {
		switch name {
		case "Acct 9":
			return "investment", 0.9
		case "Acct 7":
			return "loan", 0.2
		case "Acct 9 renamed":
			return "credit", 0.8
		}
		return "", 0
	})
	a := categoryApp(t)
	a.jev = fake.client()
	if _, err := a.db.Exec(`DELETE FROM accounts; INSERT INTO accounts(id,item_id,institution,name,current,guessed_type,guess_confident,user_type) VALUES
		('sf:mystery','item','Test Bank','Acct 9',500,'other',false,''),
		('sf:low','item','Test Bank','Acct 7',-500,'credit',false,''),
		('sf:visa','item','Test Bank','Sapphire',-100,'credit',true,''),
		('sf:mine','item','Test Bank','Acct 5',100,'other',false,'depository')`); err != nil {
		t.Fatal(err)
	}
	a.jevAccountTypes(context.Background())
	if fake.requests() != 1 {
		t.Fatalf("want one batched request, got %d", fake.requests())
	}
	body := string(fake.bodies[0])
	for _, banned := range []string{"Sapphire", "Acct 5", "sf:", "500", "100", "Bearer", testJevKey} {
		if strings.Contains(body, banned) {
			t.Errorf("request contains %q: %s", banned, body)
		}
	}
	for _, want := range []string{`"institution":"Test Bank"`, `"balance_sign":"positive"`, `"balance_sign":"negative"`, `"name":"Acct 9"`} {
		if !strings.Contains(body, want) {
			t.Errorf("request missing %s: %s", want, body)
		}
	}
	if g, c, u := a.acct(t, "sf:mystery"); g != "investment" || !c || u != "" {
		t.Errorf("mystery = %q %v %q", g, c, u)
	}
	if g, c, _ := a.acct(t, "sf:low"); g != "credit" || c {
		t.Errorf("below threshold must stay unconfident: %q %v", g, c)
	}
	if g, c, u := a.acct(t, "sf:mine"); g != "other" || c || u != "depository" {
		t.Errorf("user-set account touched: %q %v %q", g, c, u)
	}
	// The effective type is the Jev guess, and the API reports it as a guess, not a user choice.
	if got := a.acctState(t, "sf:mystery"); got != (acctState{"investment", "guess", true}) {
		t.Errorf("api state = %+v", got)
	}

	a.jevAccountTypes(context.Background()) // same names: nothing to ask
	if fake.requests() != 1 {
		t.Errorf("re-asked with unchanged names: %d requests", fake.requests())
	}
	// A user override always wins, then clearing it brings the Jev guess back.
	a.call(t, "PATCH", "/api/accounts/sf:mystery", map[string]string{"type": "loan"}, 200, nil)
	if got := a.acctState(t, "sf:mystery"); got != (acctState{"loan", "user", true}) {
		t.Errorf("override = %+v", got)
	}
	a.call(t, "PATCH", "/api/accounts/sf:mystery", map[string]string{"type": ""}, 200, nil)
	if got := a.acctState(t, "sf:mystery"); got != (acctState{"investment", "guess", true}) {
		t.Errorf("after clearing = %+v", got)
	}

	// Rename: asked again, alone.
	a.db.Exec(`UPDATE accounts SET name='Acct 9 renamed',guessed_type='other',guess_confident=false WHERE id='sf:mystery'`)
	a.jevAccountTypes(context.Background())
	if fake.requests() != 2 || strings.Contains(string(fake.bodies[1]), "Acct 7") {
		t.Fatalf("rename re-ask: %d requests, %s", fake.requests(), fake.bodies[len(fake.bodies)-1])
	}
	if g, c, _ := a.acct(t, "sf:mystery"); g != "credit" || !c {
		t.Errorf("after rename = %q %v", g, c)
	}
	// A user type set after Jev answered is never changed by a later Jev answer.
	a.db.Exec(`UPDATE accounts SET user_type='depository',name='Acct 9' WHERE id='sf:mystery'`)
	a.jevAccountTypes(context.Background())
	if _, _, u := a.acct(t, "sf:mystery"); u != "depository" || fake.requests() != 2 {
		t.Errorf("user_type = %q, requests %d", u, fake.requests())
	}
	if strings.Contains(logs.String(), testJevKey) {
		t.Error("key in logs")
	}
}

func TestSyncSucceedsWhenJevFailsAndKeepsJevGuess(t *testing.T) {
	logs := captureLog(t)
	sfin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"accounts":[{"org":{"name":"Test Bank"},"id":"mystery","name":"Acct 9","balance":"5.00"}]}`)
	}))
	defer sfin.Close()
	fake := newFakeJev(t, func(_, _ string) (string, float64) { return "investment", 0.9 })
	fake.status = 503
	a := categoryApp(t)
	a.db.Exec(`DELETE FROM accounts`)
	a.jev = fake.client()
	a.simplefin = simplefinClient{client: sfin.Client(), accessURL: strings.Replace(sfin.URL, "https://", "https://user:pass@", 1)}
	if err := a.ensureSimplefinItem(); err != nil {
		t.Fatal(err)
	}
	sync := func() {
		t.Helper()
		if err := a.syncSimplefin(context.Background()); err != nil {
			t.Fatalf("sync failed: %v", err)
		}
	}
	sync()
	if g, c, _ := a.acct(t, "sf:mystery"); g != "other" || c {
		t.Errorf("after failed Jev = %q %v", g, c)
	}
	if !strings.Contains(logs.String(), "jev account types: jev returned HTTP 503") {
		t.Errorf("log = %q", logs.String())
	}
	if fake.requests() != 1 {
		t.Fatalf("requests = %d", fake.requests())
	}
	fake.mu.Lock()
	fake.status = 0
	fake.mu.Unlock()
	sync() // failures are not recorded as asked, so this retries and succeeds
	if g, c, _ := a.acct(t, "sf:mystery"); g != "investment" || !c {
		t.Errorf("after Jev answer = %q %v", g, c)
	}
	sync() // the sync's own local guess must not wipe the Jev answer, and it is not re-asked
	if g, c, _ := a.acct(t, "sf:mystery"); g != "investment" || !c || fake.requests() != 2 {
		t.Errorf("after re-sync = %q %v, %d requests", g, c, fake.requests())
	}
	if strings.Contains(logs.String(), testJevKey) {
		t.Error("key in logs")
	}
}

func TestJevAskedAfterSync(t *testing.T) {
	logs := captureLog(t)
	var mu sync.Mutex
	late := false // a merchant only a later sync brings
	posted := time.Now().Add(-24 * time.Hour).Unix()
	sfin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		extra := ""
		if late {
			extra = fmt.Sprintf(`,{"id":"pine","posted":%d,"amount":"-33.00","description":"PINE GROVE BOOKS","payee":"Pine Grove Books"}`, posted)
		}
		mu.Unlock()
		fmt.Fprintf(w, `{"accounts":[{"org":{"name":"Test Bank"},"id":"checking","name":"Checking","balance":"50.00","transactions":[
			{"id":"cafe","posted":%d,"amount":"-12.50","description":"POS DEBIT 0117","payee":"Cafe Nero"},
			{"id":"tool","posted":%d,"amount":"-84.00","description":"SQ *TOOLSHED #4","payee":"Toolshed"},
			{"id":"ks","posted":%d,"amount":"-25.00","description":"KING SOOPERS #1","payee":"KING SOOPERS"}%s]}]}`,
			posted, posted, posted, extra)
	}))
	defer sfin.Close()
	fake := newFakeJev(t, func(_, name string) (string, float64) {
		switch name {
		case "Cafe Nero":
			return "Dining", 0.9
		case "Toolshed", "Pine Grove Books":
			return "Shopping", 0.8
		}
		return "", 0
	})
	a := categoryApp(t)
	a.db.Exec(`DELETE FROM accounts`) // only the synced Checking account, whose type the local rules place confidently
	a.jev = fake.client()
	a.simplefin = simplefinClient{client: sfin.Client(), accessURL: strings.Replace(sfin.URL, "https://", "https://user:pass@", 1)}
	if err := a.ensureSimplefinItem(); err != nil {
		t.Fatal(err)
	}
	sync := func() {
		t.Helper()
		if err := a.syncSimplefin(context.Background()); err != nil {
			t.Fatalf("sync failed: %v", err)
		}
	}
	// One batched request for the two merchants the local sources cannot answer (King Soopers matches a keyword).
	sync()
	if fake.requests() != 1 {
		t.Fatalf("after first sync: %d Jev requests", fake.requests())
	}
	if body := string(fake.bodies[0]); !strings.Contains(body, "Cafe Nero") || !strings.Contains(body, "Toolshed") || strings.Contains(strings.ToLower(body), "king soopers") {
		t.Errorf("first request: %s", body)
	}
	got := a.suggestions(t)
	if s := got["cafe nero"]; s.Source != "jev" || s.Category != "Dining" {
		t.Errorf("cafe nero = %+v", s)
	}
	if s := got["toolshed"]; s.Source != "jev" || s.Category != "Shopping" {
		t.Errorf("toolshed = %+v", s)
	}
	if s := got["king soopers"]; s.Source != "keyword" || s.Category != "Groceries" {
		t.Errorf("king soopers = %+v", s)
	}
	// The saved answers cover these merchants: the second sync asks nothing.
	sync()
	if fake.requests() != 1 {
		t.Fatalf("after second sync: %d Jev requests", fake.requests())
	}

	// A failing Jev never fails the sync: the new merchant is asked about, the failure is only logged.
	mu.Lock()
	late = true
	mu.Unlock()
	fake.mu.Lock()
	fake.status = 500
	fake.mu.Unlock()
	sync()
	if fake.requests() != 2 {
		t.Fatalf("failed ask not attempted: %d requests", fake.requests())
	}
	if !strings.Contains(logs.String(), "jev suggestions: jev returned HTTP 500") {
		t.Errorf("log = %q", logs.String())
	}
	var n int
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM jev_suggestions WHERE merchant_key='pine grove books'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("failed ask recorded as answered: %d (%v)", n, err)
	}
	fake.mu.Lock()
	fake.status = 0
	fake.mu.Unlock()

	// The owner categorizes Cafe Nero, then asks Jev again: only Toolshed's saved answer is forgotten,
	// Cafe Nero's stays, and the re-ask runs in the background.
	a.call(t, "POST", "/api/suggestions/accept", map[string]any{"merchant": "cafe nero", "category": "Dining"}, 200, nil)
	var cleared map[string]int
	a.call(t, "DELETE", "/api/suggestions/jev", nil, 200, &cleared)
	if cleared["cleared"] != 1 {
		t.Errorf("cleared = %v, want only Toolshed's answer", cleared)
	}
	fake.waitFor(t, 3)
	// The re-ask covers Toolshed and the new merchant; Cafe Nero is categorized, so it is household context only.
	if body := string(fake.bodies[2]); !strings.Contains(body, "Toolshed") || !strings.Contains(body, "Pine Grove Books") || strings.Contains(body, `"name":"Cafe Nero"`) {
		t.Errorf("re-ask request: %s", body)
	}
	var category string
	for i := 0; ; i++ {
		err := a.db.QueryRow(`SELECT category FROM jev_suggestions WHERE merchant_key='pine grove books'`).Scan(&category)
		if err == nil {
			break
		}
		if i == 200 {
			t.Fatalf("background re-ask never saved an answer for pine grove books: %v", err)
		}
		time.Sleep(25 * time.Millisecond)
	}
	if category != "Shopping" {
		t.Errorf("pine grove books = %q", category)
	}
	var saved string
	if err := a.db.QueryRow(`SELECT category FROM jev_suggestions WHERE merchant_key='cafe nero'`).Scan(&saved); err != nil || saved != "Dining" {
		t.Errorf("categorized merchant's saved answer = %q (%v)", saved, err)
	}
	if s := a.suggestions(t)["pine grove books"]; s.Source != "jev" || s.Category != "Shopping" {
		t.Errorf("pine grove books = %+v", s)
	}
	if strings.Contains(logs.String(), testJevKey) {
		t.Error("key in logs")
	}
}

func TestConfigJevEnabled(t *testing.T) {
	a := categoryApp(t)
	for _, on := range []bool{false, true} {
		if on {
			a.jev = &jevClient{key: testJevKey}
		}
		var cfg map[string]any
		a.call(t, "GET", "/api/config", nil, 200, &cfg)
		if cfg["jev_enabled"] != on {
			t.Errorf("jev_enabled = %v, want %v", cfg["jev_enabled"], on)
		}
		if strings.Contains(fmt.Sprint(cfg), testJevKey) {
			t.Error("key in config")
		}
	}
}

func TestJevScrub(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"7-ELEVEN", "7-ELEVEN"},
		{"SQ *CORNER CAFE 12", "SQ *CORNER CAFE 12"},
		{"TST* GRILL 99", "TST* GRILL 99"},
		{"7-ELEVEN STORE 5678", "7-ELEVEN STORE #"},
		{"DEBIT PURCHASE ****4321", "DEBIT PURCHASE #"},
		{"ACH PAYMENT XXXX987654", "ACH PAYMENT #"},
	} {
		if got := jevScrub(c.in); got != c.want {
			t.Errorf("jevScrub(%q) = %q, want %q", c.in, got, c.want)
		}
	}

	seven, tool := 0, 0
	check := func(d string) {
		switch {
		case strings.Contains(d, "7-ELEVEN"):
			if d != "7-ELEVEN STORE #" {
				t.Errorf("masked description = %q", d)
			}
			seven++
		case strings.Contains(d, "AUSTIN"):
			if d != "TOOL DEPOT # AUSTIN TX" {
				t.Errorf("masked description = %q", d)
			}
			tool++
		default:
			t.Errorf("unexpected description %q", d)
		}
	}

	a, fake, today := jevAlertApp(t, func(_, _ string) (string, float64) { return "Other", 0.9 })
	a.addTx(t, "e1", "7-ELEVEN STORE 5678", -1200)
	a.addTx(t, "e2", "7-ELEVEN STORE 5679", -1300) // identical after masking: only one is sent
	a.addCharge(t, "tool", "2026-09-12", "TOOL DEPOT 4321 AUSTIN TX", 59000)
	a.jevMerchants(context.Background()) // merchant suggestions
	if err := a.detectAlerts(context.Background(), today); err != nil {
		t.Fatal(err) // merchant locations and alert triage
	}

	fake.mu.Lock()
	bodies := make([]string, len(fake.bodies))
	for i, b := range fake.bodies {
		bodies[i] = string(b)
	}
	fake.mu.Unlock()
	digits := regexp.MustCompile(`\d{4,}`)
	markers := map[string]bool{`"bank_descriptions"`: false, `"descriptions"`: false, `"description"`: false}
	for _, body := range bodies {
		if m := digits.FindString(body); m != "" {
			t.Errorf("request body contains the number %q: %s", m, body)
		}
		for marker := range markers {
			if strings.Contains(body, marker) {
				markers[marker] = true
			}
		}
		var req struct {
			State struct {
				Merchants map[string]struct {
					BankDescs []string `json:"bank_descriptions"`
					Descs     []string `json:"descriptions"`
				} `json:"merchants"`
				Charges map[string]struct {
					Description string `json:"description"`
				} `json:"charges"`
			} `json:"state"`
		}
		if err := json.Unmarshal([]byte(body), &req); err != nil {
			t.Fatal(err)
		}
		for _, m := range req.State.Merchants {
			for _, d := range append(m.BankDescs, m.Descs...) {
				check(d)
			}
		}
		for _, c := range req.State.Charges {
			check(c.Description)
		}
	}
	for marker, sent := range markers {
		if !sent {
			t.Errorf("no request with %s reached Jev", marker)
		}
	}
	if seven != 1 {
		t.Errorf("7-ELEVEN descriptions sent = %d, want 1 (identical after masking are dropped)", seven)
	}
	if tool != 4 { // suggestion, location, and triage of both its alerts
		t.Errorf("TOOL DEPOT descriptions sent = %d, want 4", tool)
	}
	if !strings.Contains(strings.Join(bodies, "\n"), "7-ELEVEN") {
		t.Error("7-ELEVEN did not survive masking unchanged")
	}
}

// TestJevAccuracy: the saved Jev answers are judged against the owner's own categories. Covers a match, a
// mismatch, a merged merchant judged through its merge target's remembered category and the root's transactions,
// and the merchants that must not count:
// one categorized only by a rule, one still uncategorized, one with an empty saved answer.
func TestJevAccuracy(t *testing.T) {
	a := categoryApp(t)
	a.addTx(t, "m1", "ACME WIDGETS 55", -2500) // acme widgets: 2x Shopping beats 1x Groceries
	a.addTx(t, "m2", "ACME WIDGETS 56", -3500)
	a.addTx(t, "m8", "ACME WIDGETS 57", -1500)
	a.addTx(t, "m3", "BETA BOOKS", -2000)         // mismatch: Jev said Shopping, the owner chose Groceries
	a.addTx(t, "m4", "CORNER CAFE", -500)         // merged into main brew
	a.addTx(t, "m5", "MAIN BREW CO", -600)        // remembers Dining; no user_category anywhere
	a.addTx(t, "m6", "GAMMA GARAGE", -800)        // gets its category from a rule only
	a.addTx(t, "m7", "DELTA DEPOT", -900)         // under 50% band, matches
	a.addTx(t, "m9", "EPSILON ELECTRONICS", -700) // Jev answered, the owner never did
	a.addTx(t, "m10", "ZETA ZONE", -400)          // saved answer is empty: not judged
	for id, cat := range map[string]string{"m1": "Shopping", "m2": "Shopping", "m8": "Groceries", "m3": "Groceries", "m7": "Home", "m10": "Home"} {
		if _, err := a.db.Exec(`UPDATE transactions SET user_category=$1 WHERE id=$2`, cat, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.db.Exec(`INSERT INTO rules(pattern,category) VALUES('gamma','Groceries'); UPDATE merchants SET category='Dining' WHERE key='main brew';
		UPDATE merchants SET merged_into='main brew' WHERE key='corner cafe'`); err != nil {
		t.Fatal(err)
	}
	if err := applyRules(context.Background(), a.db); err != nil { // gamma garage becomes rule-categorized
		t.Fatal(err)
	}
	// corner cafe is merged into main brew, so its answer is judged through the root's category.
	if _, err := a.db.Exec(`INSERT INTO jev_suggestions(merchant_key,category,confidence) VALUES
		('acme widgets','Shopping',0.95),
		('beta books','Shopping',0.8),
		('corner cafe','Dining',0.6),
		('gamma garage','Shopping',0.7),
		('delta depot','Home',0.4),
		('epsilon electronics','Shopping',0.95),
		('zeta zone','',0)`); err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		JevAccuracy map[string]struct {
			Merchants int64 `json:"merchants"`
			Matches   int64 `json:"matches"`
		} `json:"jev_accuracy"`
	}
	a.call(t, "GET", "/api/config", nil, 200, &cfg)
	want := map[string][2]int64{"90_up": {1, 1}, "75_to_89": {1, 0}, "50_to_74": {1, 1}, "under_50": {1, 1}}
	if len(cfg.JevAccuracy) != len(want) {
		t.Fatalf("jev_accuracy = %v", cfg.JevAccuracy)
	}
	for band, w := range want {
		if g := cfg.JevAccuracy[band]; g.Merchants != w[0] || g.Matches != w[1] {
			t.Errorf("band %s = %d merchants, %d matches; want %d, %d", band, g.Merchants, g.Matches, w[0], w[1])
		}
	}
}
