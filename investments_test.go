package main

import (
	"context"
	"testing"
)

func TestInvestmentActivityKinds(t *testing.T) {
	db, err := openTestDB(t)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO items(id) VALUES('item');
		INSERT INTO accounts(id,item_id,name,guessed_type) VALUES('chk','item','Checking','depository'),('brk','item','Brokerage','investment'),('stock','item','Stock Plan','other')`); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{}
	for _, r := range []struct {
		id, account, date, name string
		amount                  int
		transfer                any
		kind                    string // "" = not in the view
	}{
		{"pay-in", "brk", "2026-08-01", "CASH", 100000, "chk-out", "contribution"},
		{"chk-out", "chk", "2026-08-01", "CONTOSO BUY INVESTMENT", -100000, "pay-in", ""},
		{"k401", "brk", "2026-08-02", "contribution", 125000, nil, "contribution"},
		{"funds", "brk", "2026-08-02", "Funds Received", 50000, nil, "contribution"},
		{"wd", "brk", "2026-08-02", "Withdrawal", -2000, nil, "contribution"},
		{"vest", "stock", "2026-08-03", "RESTRICTED STOCK LAPSE", 0, nil, "contribution"},
		{"espp", "stock", "2026-08-03", "EMPLOYEE STOCK PURCHASE PLAN DEPOSIT", 0, nil, "contribution"},
		{"jto", "stock", "2026-08-04", "Journal To Account XY99", -80000, nil, "contribution"},
		{"jfrm", "brk", "2026-08-09", "JOURNAL FRM ...999", 80000, nil, "contribution"},
		{"div", "brk", "2026-08-05", "Dividend", 3000, nil, "income"},
		{"bankint", "stock", "2026-08-05", "BANK INT 060126-070126 FABRIKAM BANK", 11, nil, "income"},
		{"reinv", "brk", "2026-08-05", "Reinvestment", -3000, nil, "internal"},
		{"sf-div", "brk", "2026-08-06", "ACME 500 INDEX FUND", 1200, nil, "income"}, // SimpleFIN's reinvested dividend pair
		{"sf-reinv", "brk", "2026-08-06", "ACME 500 INDEX FUND", -1200, nil, "internal"},
		{"sf-buy", "brk", "2026-08-07", "ACME 500 INDEX FUND", -50000, nil, "internal"},
		{"buy", "brk", "2026-08-07", "Buy", -50000, nil, "internal"},
		{"sweep", "brk", "2026-08-08", "Sweep in", -1000, nil, "internal"},
		{"sale", "stock", "2026-08-08", "SHARESALE", 80000, nil, "contribution"}, // when a $0 vest gets its value
		{"conv-in", "brk", "2026-08-09", "Conversion (incoming)", -7500, nil, "contribution"},
		{"conv-out", "stock", "2026-08-09", "Conversion (outgoing)", 7500, nil, "contribution"},
	} {
		if _, err := db.Exec(`INSERT INTO transactions(id,account_id,date,amount,name,transfer_id) VALUES($1,$2,$3,$4,$5,$6)`, r.id, r.account, r.date, r.amount, r.name, r.transfer); err != nil {
			t.Fatal(err)
		}
		if r.kind != "" {
			want[r.id] = r.kind
		}
	}
	rows, err := db.Query(`SELECT id, kind FROM investment_activity`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var id, kind string
		if err := rows.Scan(&id, &kind); err != nil {
			t.Fatal(err)
		}
		got[id] = kind
	}
	for id, k := range want {
		if got[id] != k {
			t.Errorf("%s = %q, want %q", id, got[id], k)
		}
	}
	var in, out int64
	if err := db.QueryRow(`SELECT (SELECT amount FROM investment_activity WHERE id='conv-in'), (SELECT amount FROM investment_activity WHERE id='conv-out')`).Scan(&in, &out); err != nil || in != 7500 || out != -7500 {
		t.Errorf("conversion amounts = %d, %d (%v); want +7500 into the Roth, -7500 out of the traditional IRA", in, out, err)
	}
	if len(got) != len(want) {
		t.Errorf("view has %d rows, want %d (cash accounts stay out): %v", len(got), len(want), got)
	}
}

// The duplicate-sale filter must drop only a true gross/net duplicate, not same-named payouts that are
// normal activity: several dividends or contributions reinvested on one day, or several sales journaled out.
func TestActivityKeepsSameDayRows(t *testing.T) {
	db, err := openTestDB(t)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO items(id) VALUES('item');
		INSERT INTO accounts(id,item_id,name,guessed_type) VALUES('brk','item','Fabrikam Broker','investment')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO transactions(id,account_id,date,amount,name) VALUES
		-- 2026-09-01: three dividends, each reinvested by its own outflow.
		('div-1','brk','2026-09-01',10000,'Dividend'),
		('div-2','brk','2026-09-01',20000,'Dividend'),
		('div-3','brk','2026-09-01',30000,'Dividend'),
		('reinv-1','brk','2026-09-01',-10000,'Reinvestment'),
		('reinv-2','brk','2026-09-01',-20000,'Reinvestment'),
		('reinv-3','brk','2026-09-01',-30000,'Reinvestment'),
		-- 2026-09-02: a retirement-plan payday: two contributions, each bought.
		('pay-1','brk','2026-09-02',50000,'Contribution'),
		('pay-2','brk','2026-09-02',25000,'Contribution'),
		('buy-1','brk','2026-09-02',-50000,'Buy'),
		('buy-2','brk','2026-09-02',-25000,'Buy'),
		-- 2026-09-03: two sales under one name, each journaled out.
		('sale-1','brk','2026-09-03',100000,'Sale'),
		('sale-2','brk','2026-09-03',300000,'Sale'),
		('jour-1','brk','2026-09-03',-100000,'Journal To Checking XY99'),
		('jour-2','brk','2026-09-03',-300000,'Journal To Checking XY99'),
		-- 2026-09-04: a sale sent twice while it settles: once gross, once net of a small fee, then a journal
		-- out equal to the net. Only the net one counts.
		('gross','brk','2026-09-04',100000,'Sale'),
		('net','brk','2026-09-04',99500,'Sale'),
		('jour','brk','2026-09-04',-99500,'Journal To Checking XY99')`); err != nil {
		t.Fatal(err)
	}
	// All three same-day payouts stay: each day's counted rows sum to the full amount, and on 2026-09-04 only
	// the net sale is left (the gross 100000 duplicate is dropped, so internal is 99500, not 199500).
	for _, c := range []struct {
		date, kind string
		sum        int64
	}{
		{"2026-09-01", "income", 60000},       // all three dividends counted
		{"2026-09-02", "contribution", 75000}, // both contributions counted
		{"2026-09-03", "internal", 400000},    // both sales counted, each journaled out
		{"2026-09-04", "internal", 99500},     // only the net sale counted
	} {
		var got int64
		if err := db.QueryRow(`SELECT COALESCE(SUM(amount), 0) FROM investment_activity WHERE date = $1 AND kind = $2`, c.date, c.kind).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != c.sum {
			t.Errorf("%s %s = %d, want %d", c.date, c.kind, got, c.sum)
		}
	}
}

func TestInvestmentsBreakdown(t *testing.T) {
	db, err := openTestDB(t)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO items(id) VALUES('item');
		INSERT INTO accounts(id,item_id,institution,name,guessed_type) VALUES('brk','item','Contoso Investments','Brokerage','investment'),('stock','item','Fabrikam Securities','Stock Plan','investment');
		INSERT INTO balances(account_id,date,current) VALUES
			('brk','2026-05-31',1000000),('brk','2026-06-30',1200000),('brk','2026-07-31',1300000),
			('stock','2026-05-31',500000),('stock','2026-06-14',500000),('stock','2026-06-15',1300000),('stock','2026-07-31',1250000);
		INSERT INTO transactions(id,account_id,date,amount,name) VALUES
			('dep','brk','2026-06-10',100000,'Funds Received'),      -- added 1,000
			('div','brk','2026-07-01',5000,'Dividend'),              -- dividends 50
			('buy','brk','2026-06-11',-100000,'Buy'),                -- internal
			('vest','stock','2026-06-15',0,'RESTRICTED STOCK LAPSE'),  -- $0: the shares' value arrives with the sale
			('sale','stock','2026-06-16',800000,'SHARESALE')`); err != nil {
		t.Fatal(err)
	}
	got, err := (&app{db: db}).investments(context.Background(), "all")
	if err != nil {
		t.Fatal(err)
	}
	accts := got["accounts"].([]investmentAccount)
	by := map[string]investmentAccount{}
	for _, a := range accts {
		by[a.ID] = a
	}
	b, r := by["brk"], by["stock"]
	// "all" starts from the first balance (05-31).
	if b.Start != 1000000 || b.End != 1300000 || b.Added != 100000 || b.Dividends != 5000 || b.Market != 1300000-1000000-100000-5000 {
		t.Errorf("brokerage = %+v", b)
	}
	if r.Added != 800000 || r.End != 1250000 || r.Market != 1250000-500000-800000 {
		t.Errorf("stock = %+v", r)
	}
	if len(b.Months) != 3 || b.Months[1].Month != "2026-06" || b.Months[1].Balance != 1200000 || b.Months[2].Added != 100000 {
		t.Errorf("brokerage months = %+v", b.Months)
	}
	ytd, err := (&app{db: db}).investments(context.Background(), "3m")
	if err != nil {
		t.Fatal(err)
	}
	if got := ytd["from"]; got != "2026-05-01" { // Jul 31 minus 3 months: Go normalizes Apr 31 to May 1
		t.Errorf("3m from = %v", got)
	}
	// A zoomed chart: June only, so the brokerage starts at May's close and ends at June's.
	jun, err := (&app{db: db}).investments(context.Background(), "2026-06..2026-06")
	if err != nil {
		t.Fatal(err)
	}
	if b := jun["accounts"].([]investmentAccount)[0]; jun["from"] != "2026-06-01" || jun["to"] != "2026-06-30" || b.Start != 1000000 || b.End != 1200000 || b.Added != 100000 || len(b.Months) != 1 {
		t.Errorf("June = %v to %v, brokerage %+v", jun["from"], jun["to"], b)
	}
}

// A rollover that arrives as a balance with no transaction of its own must not be counted as market growth.
func TestInvestmentsAllStart(t *testing.T) {
	db, err := openTestDB(t)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO items(id) VALUES('item');
		INSERT INTO accounts(id,item_id,institution,name,guessed_type) VALUES
			('idx','item','Fabrikam Securities','Index Fund','investment'),('rth','item','Contoso Investments','Roth IRA','investment'),
			('hsa','item','Fabrikam Securities','HSA','investment');
		INSERT INTO balances(account_id,date,current) VALUES
			('idx','2026-01-01',100000),('idx','2026-06-30',110000),
			('hsa','2026-02-01',25000),('hsa','2026-06-30',30000),
			('rth','2026-01-15',500000),('rth','2026-03-01',9500000),('rth','2026-06-30',12000000);
		INSERT INTO transactions(id,account_id,date,amount,name) VALUES
			('idx-pay','idx','2026-02-01',50000,'Funds Received'),
			('rth-pay','rth','2026-03-05',200000,'Payroll Contribution'),
			('rth-div','rth','2026-04-01',5000,'Dividend')`); err != nil {
		t.Fatal(err)
	}
	got, err := (&app{db: db}).investments(context.Background(), "all")
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]investmentAccount{}
	for _, a := range got["accounts"].([]investmentAccount) {
		by[a.ID] = a
	}
	// The Roth starts where it has both a balance and its first contribution (03-05), not at the 500,000 of 01-15.
	r := by["rth"]
	if r.Since != "2026-03-05" || r.Start != 9500000 || r.Added != 200000 || r.Dividends != 5000 || r.End != 12000000 {
		t.Errorf("roth = %+v", r)
	}
	if r.Market != r.End-r.Start-r.Added-r.Dividends {
		t.Errorf("roth does not add up: %+v", r)
	}
	// The index fund is followed from its first contribution; the page only adds a date when it is later than the period's.
	if got["from"] != "2026-01-01" || by["idx"].Since != "2026-02-01" || by["idx"].Start != 100000 || by["idx"].Added != 50000 || by["idx"].End != 110000 {
		t.Errorf("from = %v, index = %+v", got["from"], by["idx"])
	}
	// With nothing to count as added, the HSA starts before its first balance, at nothing, and so gets no percentage.
	if h := by["hsa"]; h.Since != "2026-02-01" || h.Start != 0 || h.Added != 0 || h.End != 30000 {
		t.Errorf("hsa = %+v", h)
	}
}
