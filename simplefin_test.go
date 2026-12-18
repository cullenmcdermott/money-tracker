package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDecimalCents(t *testing.T) {
	tests := []struct {
		input string
		want  int64
		bad   bool
	}{
		{"-12.3", -1230, false},
		{"1234.56", 123456, false},
		{"0.5", 50, false},
		{"100", 10000, false},
		{"+1.20", 120, false},
		{"1.2300", 123, false},
		{"-0.01", -1, false},
		{"92233720368547758.07", 9223372036854775807, false},
		{"", 0, true},
		{"1.234", 0, true},
		{"1.2x", 0, true},
		{".5", 0, true},
		{"1.", 0, true},
		{"92233720368547758.08", 0, true},
	}
	for _, test := range tests {
		got, err := decimalCents(test.input)
		if (err != nil) != test.bad || (!test.bad && got != test.want) {
			t.Errorf("decimalCents(%q) = %d, %v; want %d, bad=%v", test.input, got, err, test.want, test.bad)
		}
	}
}

func TestSimplefinRejectsHTTPRedirect(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "http://example.test/accounts", nil)
	if err := (simplefinClient{}).httpClient().CheckRedirect(req, nil); err == nil {
		t.Fatal("HTTP redirect accepted")
	}
}

func TestSimplefinClaimAndSync(t *testing.T) {
	now := time.Now().UTC()
	posted := now.Add(-24 * time.Hour).Unix()
	var windows [][2]int64
	var filters []string // the account= filter of each request, "" for all accounts
	failSync := false
	progress := &syncProgress{}
	var server *httptest.Server
	server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/simplefin/accounts":
			if failSync {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			user, password, ok := r.BasicAuth()
			if !ok || user != "user" || password != "pass" {
				t.Errorf("Basic auth = %q, %q, %v", user, password, ok)
			}
			if r.URL.User != nil || r.URL.Query().Get("pending") != "1" || r.URL.Query().Get("version") != "2" {
				t.Errorf("accounts URL = %s", r.URL.Redacted())
			}
			start, err := strconv.ParseInt(r.URL.Query().Get("start-date"), 10, 64)
			end, endErr := strconv.ParseInt(r.URL.Query().Get("end-date"), 10, 64)
			if err != nil || endErr != nil || end-start > 45*24*60*60 || end <= start || start < now.Add(-89*24*time.Hour).Unix() {
				t.Errorf("start-date = %d, %v", start, err)
			}
			windows = append(windows, [2]int64{start, end})
			filters = append(filters, strings.Join(r.URL.Query()["account"], ","))
			if p := progress.get(); !p.Running || p.Stage == "" || p.StartedAt.IsZero() {
				t.Errorf("progress during request = %+v", p)
			}
			balance := "100.25"
			extra := fmt.Sprintf(`,{"id":"older","posted":%d,"amount":"-5.00"}`, now.Add(-70*24*time.Hour).Unix())
			fmt.Fprintf(w, `{"errors":["One account needs attention"],"accounts":[{"org":{"name":"Test Bank","domain":"example.test"},"id":"checking","name":"Checking","currency":"USD","balance":"%s","available-balance":"90.00","balance-date":%d,"transactions":[{"id":"same","posted":%d,"amount":"-2.50","description":"Coffee","payee":"Cafe"},{"id":"pending","posted":0,"transacted_at":%d,"amount":"-1.00","description":"Hold","pending":true},{"id":"bad-date","amount":"1.00"},{"id":"bad-amount","posted":%d,"amount":"oops"}%s]},{"org":{"name":"Card Bank"},"id":"credit","name":"Credit card","currency":"USD","balance":"-20.50","balance-date":%d,"holdings":[{"symbol":"ACME","shares":"2"}],"transactions":[{"id":"same","posted":%d,"amount":"-4.00","description":"Charge"}]},{"id":"broken","name":"Broken","balance":"oops","transactions":[{"id":"valid","posted":%d,"amount":"3.00"}]}]}`, balance, posted, posted, posted, posted, extra, posted, posted, posted)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	db, err := openTestDB(t)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a := app{db: db, simplefin: simplefinClient{client: server.Client(), accessURL: strings.Replace(server.URL, "https://", "https://user:pass@", 1) + "/simplefin", progress: progress}}
	if err := a.ensureSimplefinItem(); err != nil {
		t.Fatal(err)
	}
	if err := a.ensureSimplefinItem(); err != nil { // idempotent
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	a.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/sync", nil))
	if response.Code != 200 {
		t.Fatalf("first sync: HTTP %d %s", response.Code, response.Body.String())
	}
	if len(windows) != 2 || windows[0][1] != windows[1][0] || windows[0][0] > now.Add(-89*24*time.Hour).Unix()+60 {
		t.Errorf("first sync windows = %v", windows)
	}
	response = httptest.NewRecorder()
	a.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/sync", nil))
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"running":false`) {
		t.Errorf("progress after sync: HTTP %d %s", response.Code, response.Body.String())
	}
	var warning, synced string
	if err := db.QueryRow(`SELECT last_error,last_synced_at FROM items WHERE id=$1`, simplefinItemID).Scan(&warning, &synced); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(warning, "One account needs attention") || !strings.Contains(warning, "skipped transaction checking/bad-date: no date") || !strings.Contains(warning, "skipped transaction checking/bad-amount:") || !strings.Contains(warning, "skipped balance broken:") || synced == "" {
		t.Errorf("item status = %q, %q", warning, synced)
	}
	if strings.Count(warning, "One account needs attention") != 1 {
		t.Errorf("duplicate warning: %q", warning)
	}
	var current, available sql.NullInt64
	if err := db.QueryRow(`SELECT current,available FROM accounts WHERE id='sf:broken'`).Scan(&current, &available); err != nil || current.Valid || available.Valid {
		t.Errorf("bad balance = %v, %v, %v", current, available, err)
	}
	var badBalanceCount, goodTransactionCount, badTransactionCount int
	_ = db.QueryRow(`SELECT COUNT(*) FROM balances WHERE account_id='sf:broken'`).Scan(&badBalanceCount)
	_ = db.QueryRow(`SELECT COUNT(*) FROM transactions WHERE id='sf:broken:valid'`).Scan(&goodTransactionCount)
	_ = db.QueryRow(`SELECT COUNT(*) FROM transactions WHERE id IN ('sf:checking:bad-date','sf:checking:bad-amount')`).Scan(&badTransactionCount)
	if badBalanceCount != 0 || goodTransactionCount != 1 || badTransactionCount != 0 {
		t.Errorf("bad data counts = %d balances, %d valid transactions, %d invalid transactions", badBalanceCount, goodTransactionCount, badTransactionCount)
	}
	var olderCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM transactions WHERE id='sf:checking:older'`).Scan(&olderCount); err != nil || olderCount != 1 {
		t.Errorf("older window transaction count = %d, %v", olderCount, err)
	}
	for _, account := range []struct {
		id, institution string
		current         int64
	}{
		{"sf:checking", "Test Bank", 10025},
		{"sf:credit", "Card Bank", -2050},
	} {
		var institution string
		var current, balance int64
		if err := db.QueryRow(`SELECT institution,current FROM accounts WHERE id=$1`, account.id).Scan(&institution, &current); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT current FROM balances WHERE account_id=$1 AND date=$2`, account.id, now.Format("2006-01-02")).Scan(&balance); err != nil {
			t.Fatal(err)
		}
		if institution != account.institution || current != account.current || balance != current {
			t.Errorf("account %s = %q, %d, %d", account.id, institution, current, balance)
		}
	}
	var date, merchant string
	var amount int64
	var pending bool
	if err := db.QueryRow(`SELECT date,amount,merchant,pending FROM transactions WHERE id='sf:checking:pending'`).Scan(&date, &amount, &merchant, &pending); err != nil {
		t.Fatal(err)
	}
	if date != time.Unix(posted, 0).UTC().Format("2006-01-02") || amount != -100 || merchant != "" || !pending {
		t.Errorf("pending transaction = %q, %d, %q, %v", date, amount, merchant, pending)
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM transactions WHERE id IN ('sf:checking:same','sf:credit:same')`).Scan(&count); err != nil || count != 2 {
		t.Errorf("account-scoped transaction IDs: count %d, %v", count, err)
	}
	response = httptest.NewRecorder()
	a.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/sync", nil))
	if response.Code != 200 {
		t.Fatalf("sync: HTTP %d %s", response.Code, response.Body.String())
	}
	if len(windows) != 3 || filters[2] != "" || windows[2][0] < now.Add(-44*24*time.Hour).Unix()-60 || windows[2][0] > now.Add(-44*24*time.Hour).Unix()+60 {
		t.Errorf("repeat sync should read from 44 days before the last one: %v", windows)
	}
	// A row still pending from 60 days ago is read again, back to its date.
	if _, err := db.Exec(`INSERT INTO transactions(id,account_id,date,amount,name,pending) VALUES('old-hold','sf:checking',$1,-500,'SHARESALE',true)`, now.Add(-60*24*time.Hour).Format(time.DateOnly)); err != nil {
		t.Fatal(err)
	}
	response = httptest.NewRecorder()
	a.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/sync", nil))
	if want := now.Add(-60 * 24 * time.Hour).Truncate(24 * time.Hour).Unix(); response.Code != 200 || len(windows) != 5 || windows[3][0] != want || windows[4][0] != want+45*24*60*60 {
		t.Errorf("sync with an old pending row: HTTP %d, windows %v, want a start of %d", response.Code, windows, want)
	}
	var stale int // not sent again, so it was a hold that went away
	if err := db.QueryRow(`SELECT COUNT(*) FROM transactions WHERE id='old-hold'`).Scan(&stale); err != nil || stale != 0 {
		t.Errorf("old pending row left behind: %d, %v", stale, err)
	}
	var holdings int // both syncs send the holding; the second replaces the first
	if err := db.QueryRow(`SELECT COUNT(*) FROM holdings WHERE account_id='sf:credit' AND raw->>'symbol'='ACME'`).Scan(&holdings); err != nil || holdings != 1 {
		t.Errorf("holdings = %d, %v", holdings, err)
	}
	if _, err := db.Exec(`UPDATE items SET last_synced_at=$1 WHERE id=$2`, now.Add(-200*24*time.Hour).Format(time.RFC3339), simplefinItemID); err != nil {
		t.Fatal(err)
	}
	response = httptest.NewRecorder()
	a.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/sync", nil))
	if response.Code != 200 || len(windows) != 7 {
		t.Errorf("stale sync: HTTP %d, windows %v", response.Code, windows)
	}
	response = httptest.NewRecorder()
	a.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/items", nil))
	if response.Code != 200 || !strings.Contains(response.Body.String(), "Test Bank") || strings.Contains(response.Body.String(), "user:pass") {
		t.Errorf("items: HTTP %d %s", response.Code, response.Body.String())
	}
	// An account added in Bridge since the last sync: the recent read plus only its older history, in 45-day windows.
	if _, err := db.Exec(`DELETE FROM accounts WHERE id='sf:credit'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE items SET last_synced_at=$1 WHERE id=$2`, now.Format(time.RFC3339), simplefinItemID); err != nil {
		t.Fatal(err)
	}
	response = httptest.NewRecorder()
	a.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/sync", nil))
	if response.Code != 200 || len(windows) != 9 || filters[7] != "" || filters[8] != "credit" || windows[8][1] != windows[7][0] {
		t.Errorf("new account backfill: HTTP %d, windows %v, filters %q", response.Code, windows, filters)
	}
	var creditBalance int64
	if err := db.QueryRow(`SELECT current FROM accounts WHERE id='sf:credit'`).Scan(&creditBalance); err != nil || creditBalance != -2050 {
		t.Errorf("backfilled account balance = %d, %v", creditBalance, err)
	}
	failSync = true
	if _, err := db.Exec(`UPDATE items SET last_synced_at=$1 WHERE id=$2`, now.Add(-200*24*time.Hour).Format(time.RFC3339), simplefinItemID); err != nil {
		t.Fatal(err)
	}
	response = httptest.NewRecorder()
	a.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/sync", nil))
	var lastError string
	_ = db.QueryRow(`SELECT last_error FROM items WHERE id=$1`, simplefinItemID).Scan(&lastError)
	if response.Code != http.StatusBadGateway || !strings.Contains(response.Body.String(), "HTTP 503") || !strings.Contains(lastError, "HTTP 503") || strings.Contains(response.Body.String()+lastError, "pass") {
		t.Errorf("failed sync: HTTP %d %s, last_error %q", response.Code, response.Body.String(), lastError)
	}
	var spent int
	if err := db.QueryRow(`SELECT COUNT(*) FROM simplefin_requests`).Scan(&spent); err != nil || spent != 10 {
		t.Errorf("tracked requests = %d, %v; want 10 (nine windows and the failed one)", spent, err)
	}
	if _, err := db.Exec(`INSERT INTO simplefin_requests(at) SELECT now() - interval '25 hours' UNION ALL SELECT now() FROM generate_series(1, 15)`); err != nil {
		t.Fatal(err)
	}
	failSync = false
	response = httptest.NewRecorder()
	a.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/sync", nil))
	if response.Code != http.StatusBadGateway || !strings.Contains(response.Body.String(), "limit of 24 requests") || len(windows) != 9 {
		t.Errorf("sync over budget: HTTP %d %s, windows %v", response.Code, response.Body.String(), windows)
	}
}

// A sync that runs late in the evening stores the balance under the owner's local day, not the next
// day that has already begun in UTC (the image ships no zone data, so TZ relies on the embedded time/tzdata).
func TestBalanceDateIsLocal(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("no zone data: %v", err)
	}
	now := time.Date(2026, 9, 30, 23, 30, 0, 0, loc) // already 2026-10-01 in UTC
	a, db := newFakeBridge(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"accounts":[{"id":"checking","name":"Checking","currency":"USD","balance":"12.34","transactions":[]}]}`)
	})
	a.simplefin.now = func() time.Time { return now }
	if _, err := db.Exec(`INSERT INTO accounts(id,item_id,name,guessed_type) VALUES('sf:checking','simplefin','Checking','depository')`); err != nil {
		t.Fatal(err)
	}
	if err := a.syncSimplefin(context.Background()); err != nil {
		t.Fatal(err)
	}
	var date string
	if err := db.QueryRow(`SELECT date FROM balances WHERE account_id='sf:checking'`).Scan(&date); err != nil {
		t.Fatal(err)
	}
	if date != "2026-09-30" || date == now.UTC().Format("2006-01-02") {
		t.Errorf("balance date = %q; want the owner's local day 2026-09-30, not the UTC day", date)
	}
}

// A normal daily sync is still one accounts request: 44 days back to the last sync plus the day added at
// the end is a single 45-day window, so the request budget does not change. A sync that runs more than a
// day late still makes one request too; the next sync reads the short gap after its window.
func TestDailySyncMakesOneRequest(t *testing.T) {
	for _, lag := range []time.Duration{2 * time.Hour, 23 * time.Hour, 30 * time.Hour} {
		t.Run(lag.String(), func(t *testing.T) {
			now := time.Now().UTC()
			var windows [][2]int64
			a, db := newFakeBridge(t, func(w http.ResponseWriter, r *http.Request) {
				start, _ := strconv.ParseInt(r.URL.Query().Get("start-date"), 10, 64)
				end, _ := strconv.ParseInt(r.URL.Query().Get("end-date"), 10, 64)
				windows = append(windows, [2]int64{start, end})
				fmt.Fprintf(w, `{"accounts":[{"id":"checking","name":"Checking","currency":"USD","balance":"12.34","transactions":[]}]}`)
			})
			if _, err := db.Exec(`INSERT INTO accounts(id,item_id,name,guessed_type) VALUES('sf:checking','simplefin','Checking','depository')`); err != nil {
				t.Fatal(err)
			}
			last := now.Add(-lag).Truncate(time.Second)
			if _, err := db.Exec(`UPDATE items SET last_synced_at=$1 WHERE id=$2`, last.Format(time.RFC3339), simplefinItemID); err != nil {
				t.Fatal(err)
			}
			if err := a.syncSimplefin(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(windows) != 1 {
				t.Fatalf("sync %v behind made %d accounts requests: %v", lag, len(windows), windows)
			}
			if span := windows[0][1] - windows[0][0]; span != 45*24*60*60 {
				t.Errorf("sync %v behind: window spans %d seconds; want one 45-day request", lag, span)
			}
			if want := last.Add(-44 * 24 * time.Hour).Unix(); windows[0][0] != want {
				t.Errorf("sync %v behind starts at %d; want 44 days before the last sync, %d", lag, windows[0][0], want)
			}
		})
	}
}

const testAccessURL = "https://user:s3cret@bridge.example.test/simplefin"

func TestSimplefinFromEnv(t *testing.T) {
	for _, test := range []struct {
		raw        string
		configured bool
		bad        bool
	}{
		{testAccessURL, true, false},
		{"", false, false},
		{"  ", false, false},
		{"http://user:s3cret@bridge.example.test/simplefin", false, true},
		{"https://bridge.example.test/simplefin", false, true},
		{"https://user@bridge.example.test/simplefin", false, true},
		{"not a url s3cret", false, true},
		{"https://user:s3cret@bad host/%zz", false, true},
		{"://s3cret", false, true},
	} {
		got, err := simplefinFromEnv(test.raw)
		if (err != nil) != test.bad || (got.accessURL != "") != test.configured {
			t.Errorf("simplefinFromEnv(%q) = %q, %v", test.raw, got.accessURL, err)
		}
		if err != nil && strings.Contains(err.Error(), "s3cret") {
			t.Errorf("error leaks credentials: %v", err)
		}
	}
}

func TestSimplefinRedactsErrors(t *testing.T) {
	// A dead server makes the request fail; nothing that comes back may carry the credentials.
	server := httptest.NewTLSServer(http.NotFoundHandler())
	server.Close()
	db, err := openTestDB(t)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a := app{db: db, simplefin: simplefinClient{client: server.Client(), accessURL: strings.Replace(server.URL, "https://", "https://user:s3cret@", 1)}}
	if err := a.ensureSimplefinItem(); err != nil {
		t.Fatal(err)
	}
	err = a.syncSimplefin(context.Background())
	var stored string
	_ = db.QueryRow(`SELECT last_error FROM items WHERE id=$1`, simplefinItemID).Scan(&stored)
	if err == nil || stored == "" || strings.Contains(err.Error()+stored, "s3cret") {
		t.Errorf("sync error = %v, stored %q", err, stored)
	}
	if got := a.simplefin.redact("failed GET " + a.simplefin.accessURL + " password s3cret"); strings.Contains(got, "s3cret") {
		t.Errorf("redact left the password: %q", got)
	}
}

func TestSimplefinUnconfigured(t *testing.T) {
	db, err := openTestDB(t)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a := app{db: db}
	var config struct {
		Configured bool `json:"simplefin_configured"`
	}
	response := httptest.NewRecorder()
	a.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	if err := json.Unmarshal(response.Body.Bytes(), &config); err != nil || response.Code != 200 || config.Configured {
		t.Errorf("config: HTTP %d %s, %v", response.Code, response.Body.String(), err)
	}
	response = httptest.NewRecorder()
	a.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/items", nil))
	if response.Code != 200 || strings.TrimSpace(response.Body.String()) != "[]" {
		t.Errorf("items: HTTP %d %s", response.Code, response.Body.String())
	}
	response = httptest.NewRecorder()
	a.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/sync", nil))
	if response.Code != http.StatusBadGateway || !strings.Contains(response.Body.String(), "SIMPLEFIN_ACCESS_URL") {
		t.Errorf("sync: HTTP %d %s", response.Code, response.Body.String())
	}
}

func TestClaimRoutesAreGone(t *testing.T) {
	a := app{}
	for _, r := range []struct{ method, path string }{{"POST", "/api/simplefin/claim"}, {"POST", "/api/link/token"}, {"POST", "/api/link/exchange"}, {"POST", "/api/sandbox/seed"}, {"DELETE", "/api/items/simplefin"}} {
		response := httptest.NewRecorder()
		a.routes().ServeHTTP(response, httptest.NewRequest(r.method, r.path, strings.NewReader("{}")))
		if response.Code != http.StatusNotFound && response.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s: HTTP %d", r.method, r.path, response.Code)
		}
	}
}

func claimServer(t *testing.T, status int, body string) (*httptest.Server, string) {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.ContentLength > 0 {
			t.Errorf("claim request: %s, length %d", r.Method, r.ContentLength)
		}
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(server.Close)
	return server, base64.StdEncoding.EncodeToString([]byte(server.URL + "/claim"))
}

func TestSimplefinClaimCommand(t *testing.T) {
	server, token := claimServer(t, 200, testAccessURL+"\n")
	var stdout, stderr bytes.Buffer
	if code := runSimplefinClaim(strings.NewReader("  "+token+"\n"), &stdout, &stderr, simplefinClient{client: server.Client()}); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
	if stdout.String() != testAccessURL+"\n" {
		t.Errorf("stdout = %q, want only the access URL", stdout.String())
	}
	if strings.Contains(stderr.String(), "s3cret") {
		t.Errorf("stderr leaks credentials: %q", stderr.String())
	}
}

func TestSimplefinClaimFailures(t *testing.T) {
	forbidden, forbiddenToken := claimServer(t, 403, "user:s3cret")
	badURL, badURLToken := claimServer(t, 200, "http://user:s3cret@example.test/simplefin")
	for name, test := range map[string]struct {
		input  string
		client simplefinClient
	}{
		"bad base64":      {"!!!not-base64!!!", simplefinClient{}},
		"empty":           {"", simplefinClient{}},
		"http claim URL":  {base64.StdEncoding.EncodeToString([]byte("http://bridge.example.test/claim")), simplefinClient{}},
		"credentials URL": {base64.StdEncoding.EncodeToString([]byte("https://user:s3cret@bridge.example.test/claim")), simplefinClient{}},
		"rejected":        {forbiddenToken, simplefinClient{client: forbidden.Client()}},
		"bad access URL":  {badURLToken, simplefinClient{client: badURL.Client()}},
		"unreachable":     {base64.StdEncoding.EncodeToString([]byte("https://127.0.0.1:1/claim")), simplefinClient{}},
	} {
		var stdout, stderr bytes.Buffer
		if code := runSimplefinClaim(strings.NewReader(test.input), &stdout, &stderr, test.client); code == 0 || stdout.Len() != 0 || strings.Contains(stderr.String(), "s3cret") {
			t.Errorf("%s: exit %d, stdout %q, stderr %q", name, code, stdout.String(), stderr.String())
		}
	}
}

func TestSyncDue(t *testing.T) {
	db, err := openTestDB(t)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	check := func(name string, want bool, setup string) {
		t.Helper()
		if _, err := db.Exec(`DELETE FROM simplefin_requests; DELETE FROM items; ` + setup); err != nil {
			t.Fatal(err)
		}
		if due, err := syncDue(ctx, db); err != nil || due != want {
			t.Errorf("%s: due=%v err=%v, want %v", name, due, err, want)
		}
	}
	check("never synced", true, `SELECT 1`)
	check("synced 2h ago", false, `INSERT INTO items(id,last_synced_at) VALUES('simplefin', to_char(now() - interval '2 hours','YYYY-MM-DD"T"HH24:MI:SSOF'))`)
	check("synced a day ago", true, `INSERT INTO items(id,last_synced_at) VALUES('simplefin', to_char(now() - interval '25 hours','YYYY-MM-DD"T"HH24:MI:SSOF'))`)
	check("failed attempt an hour ago", false, `INSERT INTO items(id,last_synced_at) VALUES('simplefin', to_char(now() - interval '25 hours','YYYY-MM-DD"T"HH24:MI:SSOF'));
		INSERT INTO simplefin_requests(at) VALUES(now() - interval '1 hour')`)
}

func newFakeBridge(t *testing.T, handler http.HandlerFunc) (*app, *sql.DB) {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	db, err := openTestDB(t)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}
	a := app{db: db, simplefin: simplefinClient{client: server.Client(), accessURL: strings.Replace(server.URL, "https://", "https://user:pass@", 1) + "/simplefin"}}
	if err := a.ensureSimplefinItem(); err != nil {
		t.Fatal(err)
	}
	return &a, db
}

// A brokerage never marks its sales posted, so pending rows sit at the 89-day fetch floor. The delete of the
// fetch window uses the floor's calendar date, but the fetch starts at the floor's time of day: the floor's
// day is only half covered, and a pending row posted before then is not asked for again. Rows 88, 89 and 90
// days old must all survive the sync, and the sync must never ask for more than 89 days.
func TestPendingAtSyncFloor(t *testing.T) {
	now := time.Now().UTC()
	day := func(days int) time.Time { return now.AddDate(0, 0, -days).Truncate(24 * time.Hour) }
	rows := []struct {
		id, date string
		posted   int64
	}{
		{"s88", day(88).Format(time.DateOnly), day(88).Add(12 * time.Hour).Unix()},
		{"s89", day(89).Format(time.DateOnly), day(89).Unix()}, // before the floor's time of day
		{"s90", day(90).Format(time.DateOnly), day(90).Unix()},
	}
	a, db := newFakeBridge(t, func(w http.ResponseWriter, r *http.Request) {
		start, _ := strconv.ParseInt(r.URL.Query().Get("start-date"), 10, 64)
		end, _ := strconv.ParseInt(r.URL.Query().Get("end-date"), 10, 64)
		if start < now.Add(-89*24*time.Hour).Unix() {
			t.Errorf("sync asked SimpleFIN for more than 89 days: start-date %d", start)
		}
		tx := make([]string, 0, len(rows))
		for _, row := range rows {
			if row.posted >= start && row.posted < end { // the bridge honours start-date
				tx = append(tx, fmt.Sprintf(`{"id":%q,"posted":%d,"amount":"-1000.00","description":"SHARESALE","payee":"Fabrikam Broker","pending":true}`, row.id, row.posted))
			}
		}
		fmt.Fprintf(w, `{"accounts":[{"id":"checking","name":"Checking","currency":"USD","balance":"5000.00","transactions":[%s]}]}`, strings.Join(tx, ","))
	})
	if _, err := db.Exec(`INSERT INTO accounts(id,item_id,name,guessed_type) VALUES('sf:checking','simplefin','Checking','depository')`); err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if _, err := db.Exec(`INSERT INTO transactions(id,account_id,date,amount,name,pending) VALUES($1,'sf:checking',$2,-100000,'SHARESALE',true)`, "sf:checking:"+row.id, row.date); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.syncSimplefin(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		var date string
		var pending bool
		if err := db.QueryRow(`SELECT date,pending FROM transactions WHERE id=$1`, "sf:checking:"+row.id).Scan(&date, &pending); err != nil {
			t.Errorf("%s-day-old pending row lost from the sync: %v", strings.TrimPrefix(row.id, "s"), err)
			continue
		}
		if date != row.date || !pending {
			t.Errorf("%s-day-old row = %q, pending %v; want %q and still pending (a cash account keeps the flag)", strings.TrimPrefix(row.id, "s"), date, pending, row.date)
		}
	}
}

// A brokerage that never posts its sales: a pending sale counts as posted 14 days after its date, so it
// reaches investment_activity; and when the bridge sends the same sale twice on one day while it settles --
// once gross, once net of a small fee, then a journal out equal to the net -- only the net one counts.
func TestPendingBrokerageRowSettles(t *testing.T) {
	now := time.Now().UTC()
	today := now.Truncate(24 * time.Hour)
	settled := today.AddDate(0, 0, -20) // older than 14 days: counts as posted
	recent := today.AddDate(0, 0, -2)   // younger: stays pending
	a, db := newFakeBridge(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"accounts":[
			{"id":"broker","name":"Brokerage","currency":"USD","balance":"100000.00","transactions":[
				{"id":"gross","posted":%d,"amount":"1000.00","description":"SHARESALE","payee":"Fabrikam Broker","pending":true},
				{"id":"net","posted":%d,"amount":"995.00","description":"SHARESALE","payee":"Fabrikam Broker","pending":true},
				{"id":"jour","posted":%d,"amount":"-995.00","description":"Journal To Checking XY99","pending":false},
				{"id":"hold","posted":%d,"amount":"500.00","description":"SHARESALE","payee":"Fabrikam Broker","pending":true}]},
			{"id":"checking","name":"Checking","currency":"USD","balance":"1000.00","transactions":[
				{"id":"hold","posted":%d,"amount":"-50.00","description":"Rent check","pending":true}]}]}`,
			settled.Add(12*time.Hour).Unix(), settled.Add(13*time.Hour).Unix(), settled.Add(14*time.Hour).Unix(), recent.Add(12*time.Hour).Unix(), today.AddDate(0, 0, -30).Add(12*time.Hour).Unix())
	})
	// A row an earlier sync stored that the bridge no longer sends: the sync ages it out on its own.
	if _, err := db.Exec(`INSERT INTO accounts(id,item_id,name,guessed_type) VALUES
			('sf:broker','simplefin','Brokerage','investment'),('sf:checking','simplefin','Checking','depository')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO transactions(id,account_id,date,amount,name,pending) VALUES
			('sf:broker:stale','sf:broker',$1,25000,'Contribution',true)`, today.AddDate(0, 0, -30).Format(time.DateOnly)); err != nil {
		t.Fatal(err)
	}
	if err := a.syncSimplefin(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		id      string
		pending bool
	}{
		{"sf:broker:gross", false}, // 20 days old: counts as posted
		{"sf:broker:net", false},
		{"sf:broker:jour", false},
		{"sf:broker:hold", true},   // 2 days old: still pending
		{"sf:broker:stale", false}, // aged out even though the bridge stopped sending it
		{"sf:checking:hold", true}, // a cash account keeps the flag SimpleFIN sends, 30 days on
	} {
		var pending bool
		if err := db.QueryRow(`SELECT pending FROM transactions WHERE id=$1`, row.id).Scan(&pending); err != nil {
			t.Errorf("%s missing: %v", row.id, err)
		} else if pending != row.pending {
			t.Errorf("%s pending = %v, want %v", row.id, pending, row.pending)
		}
	}
	// The settled sale reaches investment_activity as a contribution; the gross duplicate does not count.
	var kind string
	var amount int64
	if err := db.QueryRow(`SELECT kind,amount FROM investment_activity WHERE id='sf:broker:net'`).Scan(&kind, &amount); err != nil || kind != "contribution" || amount != 99500 {
		t.Errorf("net sale in investment_activity = %q, %d, %v; want contribution, 99500", kind, amount, err)
	}
	for _, id := range []string{"sf:broker:gross", "sf:broker:hold"} {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM investment_activity WHERE id=$1`, id).Scan(&count); err != nil || count != 0 {
			t.Errorf("%s counted in investment_activity: %d, %v; want not counted", id, count, err)
		}
	}
	var staleCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM investment_activity WHERE id='sf:broker:stale'`).Scan(&staleCount); err != nil || staleCount != 1 {
		t.Errorf("aged-out row in investment_activity: %d, %v; want 1", staleCount, err)
	}
}

func TestBalanceDate(t *testing.T) {
	now := time.Now().UTC()
	// One account per balance-date case: yesterday, ten days ago, absent, and a future day.
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"accounts":[{"id":"fresh","name":"Fresh Checking","currency":"USD","balance":"10.00","balance-date":%d},{"id":"old","name":"Old Checking","currency":"USD","balance":"20.00","balance-date":%d},{"id":"missing","name":"Missing Checking","currency":"USD","balance":"30.00"},{"id":"future","name":"Future Checking","currency":"USD","balance":"40.00","balance-date":%d}]}`,
			now.Add(-24*time.Hour).Unix(), now.Add(-10*24*time.Hour).Unix(), now.Add(24*time.Hour).Unix())
	}))
	defer server.Close()
	db, err := openTestDB(t)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a := app{db: db, simplefin: simplefinClient{client: server.Client(), accessURL: strings.Replace(server.URL, "https://", "https://user:pass@", 1) + "/simplefin"}}
	if err := a.ensureSimplefinItem(); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	a.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/sync", nil))
	if response.Code != 200 {
		t.Fatalf("sync: HTTP %d %s", response.Code, response.Body.String())
	}
	today := now.Truncate(24 * time.Hour).Format("2006-01-02")
	wantDate := map[string]any{
		"sf:fresh":   now.Add(-24 * time.Hour).UTC().Format("2006-01-02"),
		"sf:old":     now.Add(-10 * 24 * time.Hour).UTC().Format("2006-01-02"),
		"sf:missing": nil, // no balance-date sent
		"sf:future":  nil, // a future date is unknown
	}
	rows, err := db.Query(`SELECT id,balance_date FROM accounts ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		var bd sql.NullString
		if err := rows.Scan(&id, &bd); err != nil {
			t.Fatal(err)
		}
		var got any
		if bd.Valid {
			got = bd.String
		}
		if got != wantDate[id] {
			t.Errorf("accounts.balance_date for %s = %v, want %v", id, got, wantDate[id])
		}
	}
	rows.Close()
	// balances rows keep today's date and the synced amount, as before the balance-date column.
	wantBalance := map[string]int64{"sf:fresh": 1000, "sf:future": 4000, "sf:missing": 3000, "sf:old": 2000}
	brows, err := db.Query(`SELECT account_id,date,current FROM balances ORDER BY account_id`)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for brows.Next() {
		var id, date string
		var cents int64
		if err := brows.Scan(&id, &date, &cents); err != nil {
			t.Fatal(err)
		}
		n++
		if date != today || cents != wantBalance[id] {
			t.Errorf("balances for %s = (%s, %d), want (%s, %d)", id, date, cents, today, wantBalance[id])
		}
	}
	brows.Close()
	if n != len(wantBalance) {
		t.Errorf("balances rows = %d, want %d", n, len(wantBalance))
	}
	// GET /api/accounts returns the date, null when unknown. An account imported from a file has no
	// balance date (like the missing one above), so it also comes back null and gets no UI note.
	_, err = db.Exec(`INSERT INTO accounts(id,item_id,name,guessed_type) VALUES('sf:fileimport','simplefin','File Import Checking','depository')`)
	if err != nil {
		t.Fatal(err)
	}
	var list []struct {
		ID          string  `json:"id"`
		BalanceDate *string `json:"balance_date"`
	}
	a.call(t, "GET", "/api/accounts", nil, 200, &list)
	got := map[string]*string{}
	for _, acct := range list {
		got[acct.ID] = acct.BalanceDate
	}
	for id, want := range wantDate {
		var wantStr *string
		if s, ok := want.(string); ok {
			wantStr = &s
		}
		if (got[id] == nil) != (wantStr == nil) || (wantStr != nil && *got[id] != *wantStr) {
			t.Errorf("GET /api/accounts balance_date for %s = %v, want %v", id, got[id], want)
		}
	}
	if s, ok := got["sf:fileimport"]; !ok || s != nil {
		t.Errorf("GET /api/accounts balance_date for sf:fileimport = %v, want null", got["sf:fileimport"])
	}
}
