package main

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

func transferDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := openTestDB(t)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO items(id) VALUES('item');
		INSERT INTO accounts(id,item_id,name,guessed_type) VALUES('checking','item','Checking','depository'),('savings','item','Savings','depository')`)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func transferRow(t *testing.T, db *sql.DB, id, account, date string, amount int64, pending int) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO transactions(id,account_id,date,amount,name,pending) VALUES($1,$2,$3,$4,$5,$6)`, id, account, date, amount, id, pending != 0); err != nil {
		t.Fatal(err)
	}
}

func runTransferMatch(t *testing.T, db *sql.DB) {
	t.Helper()
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := matchTransfers(context.Background(), tx); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func transferPeer(t *testing.T, db *sql.DB, id string) sql.NullString {
	t.Helper()
	var peer sql.NullString
	if err := db.QueryRow(`SELECT transfer_id FROM transactions WHERE id=$1`, id).Scan(&peer); err != nil {
		t.Fatal(err)
	}
	return peer
}

func TestTransferPairAndCashflow(t *testing.T) {
	db := transferDB(t)
	transferRow(t, db, "out", "checking", "2026-09-01", -10000, 0)
	transferRow(t, db, "in", "savings", "2026-09-03", 10000, 0)
	transferRow(t, db, "other", "checking", "2026-09-03", -700, 0)
	runTransferMatch(t, db)
	if peer := transferPeer(t, db, "out"); !peer.Valid || peer.String != "in" {
		t.Fatalf("out transfer_id = %v", peer)
	}
	if peer := transferPeer(t, db, "in"); !peer.Valid || peer.String != "out" {
		t.Fatalf("in transfer_id = %v", peer)
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM cashflow`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("cashflow has %d rows, want unrelated transaction only", count)
	}
	var id string
	if err := db.QueryRow(`SELECT id FROM cashflow`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if id != "other" {
		t.Fatalf("cashflow row = %q, want other", id)
	}
}

func TestTransferRejectsIneligiblePairs(t *testing.T) {
	for _, tc := range []struct {
		name, inAccount, inDate string
		inAmount                int64
		outPending, inPending   int
	}{
		{"same account", "checking", "2026-09-02", 10000, 0, 0},
		{"six days", "savings", "2026-09-07", 10000, 0, 0},
		{"pending inflow", "savings", "2026-09-02", 10000, 0, 1},
		{"pending outflow", "savings", "2026-09-02", 10000, 1, 0},
		{"different amounts", "savings", "2026-09-02", 10001, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := transferDB(t)
			transferRow(t, db, "out", "checking", "2026-09-01", -10000, tc.outPending)
			transferRow(t, db, "in", tc.inAccount, tc.inDate, tc.inAmount, tc.inPending)
			runTransferMatch(t, db)
			for _, id := range []string{"out", "in"} {
				if peer := transferPeer(t, db, id); peer.Valid {
					t.Fatalf("%s transfer_id = %v", id, peer)
				}
			}
		})
	}
}

func TestTransferInflowTieOrder(t *testing.T) {
	db := transferDB(t)
	transferRow(t, db, "out", "checking", "2026-09-04", -10000, 0)
	transferRow(t, db, "later", "savings", "2026-09-05", 10000, 0)
	transferRow(t, db, "b", "savings", "2026-09-03", 10000, 0)
	transferRow(t, db, "a", "savings", "2026-09-03", 10000, 0)
	runTransferMatch(t, db)
	if peer := transferPeer(t, db, "out"); !peer.Valid || peer.String != "a" {
		t.Fatalf("out transfer_id = %v", peer)
	}
	for _, id := range []string{"b", "later"} {
		if peer := transferPeer(t, db, id); peer.Valid {
			t.Fatalf("%s transfer_id = %v", id, peer)
		}
	}
}

func TestTransferGreedyByOutflowDate(t *testing.T) {
	db := transferDB(t)
	transferRow(t, db, "early", "checking", "2026-09-01", -10000, 0)
	transferRow(t, db, "late", "checking", "2026-09-03", -10000, 0)
	transferRow(t, db, "in", "savings", "2026-09-03", 10000, 0)
	runTransferMatch(t, db)
	if peer := transferPeer(t, db, "early"); !peer.Valid || peer.String != "in" {
		t.Fatalf("early transfer_id = %v", peer)
	}
	if peer := transferPeer(t, db, "late"); peer.Valid {
		t.Fatalf("late transfer_id = %v", peer)
	}
	if peer := transferPeer(t, db, "in"); !peer.Valid || peer.String != "early" {
		t.Fatalf("in transfer_id = %v", peer)
	}
}

func TestTransferThreeDayBoundary(t *testing.T) {
	for _, tc := range []struct{ name, outDate, inDate string }{
		{"same month", "2026-09-01", "2026-09-04"},
		{"month boundary", "2026-02-27", "2026-03-02"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := transferDB(t)
			transferRow(t, db, "out", "checking", tc.outDate, -10000, 0)
			transferRow(t, db, "in", "savings", tc.inDate, 10000, 0)
			runTransferMatch(t, db)
			if peer := transferPeer(t, db, "out"); !peer.Valid || peer.String != "in" {
				t.Fatalf("out transfer_id = %v", peer)
			}
		})
	}
}

func TestTransferSkipsSameAccountAlternative(t *testing.T) {
	db := transferDB(t)
	transferRow(t, db, "out", "checking", "2026-09-01", -10000, 0)
	transferRow(t, db, "same", "checking", "2026-09-01", 10000, 0)
	transferRow(t, db, "other", "savings", "2026-09-03", 10000, 0)
	runTransferMatch(t, db)
	if peer := transferPeer(t, db, "out"); !peer.Valid || peer.String != "other" {
		t.Fatalf("out transfer_id = %v", peer)
	}
	if peer := transferPeer(t, db, "same"); peer.Valid {
		t.Fatalf("same transfer_id = %v", peer)
	}
}

func TestTransferSameSignUnmatched(t *testing.T) {
	for _, tc := range []struct {
		name   string
		amount int64
	}{
		{"zero", 0},
		{"outflows", -10000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := transferDB(t)
			transferRow(t, db, "a", "checking", "2026-09-01", tc.amount, 0)
			transferRow(t, db, "b", "savings", "2026-09-01", tc.amount, 0)
			runTransferMatch(t, db)
			for _, id := range []string{"a", "b"} {
				if peer := transferPeer(t, db, id); peer.Valid {
					t.Fatalf("%s transfer_id = %v", id, peer)
				}
			}
		})
	}
}

func TestTransferKeepsExistingMatch(t *testing.T) {
	db := transferDB(t)
	transferRow(t, db, "out", "checking", "2026-09-01", -10000, 0)
	transferRow(t, db, "in", "savings", "2026-09-03", 10000, 0)
	runTransferMatch(t, db)
	runTransferMatch(t, db)
	for id, want := range map[string]string{"out": "in", "in": "out"} {
		if peer := transferPeer(t, db, id); !peer.Valid || peer.String != want {
			t.Fatalf("unchanged rerun: %s transfer_id = %v", id, peer)
		}
	}
	if _, err := db.Exec(`INSERT INTO accounts(id,item_id,name) VALUES('third','item','Third')`); err != nil {
		t.Fatal(err)
	}
	transferRow(t, db, "closer", "third", "2026-09-03", -10000, 0)
	runTransferMatch(t, db)
	if peer := transferPeer(t, db, "out"); !peer.Valid || peer.String != "in" {
		t.Fatalf("out transfer_id = %v", peer)
	}
	if peer := transferPeer(t, db, "in"); !peer.Valid || peer.String != "out" {
		t.Fatalf("in transfer_id = %v", peer)
	}
	if peer := transferPeer(t, db, "closer"); peer.Valid {
		t.Fatalf("closer transfer_id = %v", peer)
	}
}

func TestTransferClearsStalePair(t *testing.T) {
	db := transferDB(t)
	transferRow(t, db, "out", "checking", "2026-09-01", -10000, 0)
	transferRow(t, db, "in", "savings", "2026-09-03", 10000, 0)
	runTransferMatch(t, db)
	if _, err := db.Exec(`DELETE FROM transactions WHERE id='in'`); err != nil {
		t.Fatal(err)
	}
	runTransferMatch(t, db)
	if peer := transferPeer(t, db, "out"); peer.Valid {
		t.Fatalf("out transfer_id = %v", peer)
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM cashflow WHERE id='out'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("survivor cashflow count = %d", count)
	}
}

func TestTransferRejectsPurchases(t *testing.T) {
	withCardAndBrokerage := func(t *testing.T) *sql.DB {
		t.Helper()
		db := transferDB(t)
		if _, err := db.Exec(`INSERT INTO accounts(id,item_id,name,guessed_type) VALUES
			('card','item','Contoso Card','credit'),('brk','item','Fabrikam Brokerage','investment')`); err != nil {
			t.Fatal(err)
		}
		return db
	}
	transferNamed := func(t *testing.T, db *sql.DB, id, account, date, name string, amount int64) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO transactions(id,account_id,date,amount,name,pending) VALUES($1,$2,$3,$4,$5,false)`, id, account, date, amount, name); err != nil {
			t.Fatal(err)
		}
	}

	// Purchases and investment income never pair, whatever the opposite side looks like.
	for _, tc := range []struct {
		name                string
		negAccount, negName string
		negAmount           int64
		posAccount, posName string
		posAmount           int64
	}{
		{"card charge", "card", "CORNER CAFE", -4500, "checking", "PAYROLL", 4500},
		{"fund buy", "brk", "ACME 500 INDEX FUND", -50000, "checking", "MOBILE DEPOSIT", 50000},
		{"reinvestment", "brk", "Reinvestment", -3000, "checking", "MOBILE DEPOSIT", 3000},
		{"dividend", "checking", "RENT", -3000, "brk", "DIVIDEND ACME INDEX FUND", 3000},
		{"interest", "checking", "RENT", -1100, "brk", "BANK INT 090126-093026 FABRIKAM BANK", 1100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := withCardAndBrokerage(t)
			transferNamed(t, db, "neg", tc.negAccount, "2026-09-01", tc.negName, tc.negAmount)
			transferNamed(t, db, "pos", tc.posAccount, "2026-09-03", tc.posName, tc.posAmount)
			runTransferMatch(t, db)
			for _, id := range []string{"neg", "pos"} {
				if peer := transferPeer(t, db, id); peer.Valid {
					t.Fatalf("%s transfer_id = %v", id, peer)
				}
			}
		})
	}

	// Payments into a card and moves between bank and brokerage accounts still pair.
	for _, tc := range []struct {
		name, inAccount, inName string
		amount                  int64
	}{
		{"card payment", "card", "PAYMENT THANK YOU", 10000},
		{"brokerage pay-in", "brk", "CASH", 100000},
		{"funds received", "brk", "Funds Received", 50000},
		{"journal", "brk", "JOURNAL FRM CONTOSO", 80000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := withCardAndBrokerage(t)
			transferRow(t, db, "out", "checking", "2026-09-01", -tc.amount, 0)
			transferNamed(t, db, "in", tc.inAccount, "2026-09-03", tc.inName, tc.amount)
			runTransferMatch(t, db)
			for id, want := range map[string]string{"out": "in", "in": "out"} {
				if peer := transferPeer(t, db, id); !peer.Valid || peer.String != want {
					t.Fatalf("%s transfer_id = %v, want %s", id, peer, want)
				}
			}
		})
	}

	// Pairs made before these rules clear, on both sides.
	t.Run("clears existing bad pair", func(t *testing.T) {
		db := withCardAndBrokerage(t)
		transferNamed(t, db, "charge", "card", "2026-09-01", "CORNER CAFE", -4500)
		transferNamed(t, db, "payroll", "checking", "2026-09-03", "PAYROLL", 4500)
		if _, err := db.Exec(`UPDATE transactions SET transfer_id=CASE id WHEN 'charge' THEN 'payroll' ELSE 'charge' END`); err != nil {
			t.Fatal(err)
		}
		runTransferMatch(t, db)
		for _, id := range []string{"charge", "payroll"} {
			if peer := transferPeer(t, db, id); peer.Valid {
				t.Fatalf("%s transfer_id = %v", id, peer)
			}
		}
	})
}

func TestTransferRejectsPartialPair(t *testing.T) {
	for _, blocked := range []string{"out", "in"} {
		t.Run(blocked, func(t *testing.T) {
			db := transferDB(t)
			transferRow(t, db, "out", "checking", "2026-09-01", -10000, 0)
			transferRow(t, db, "in", "savings", "2026-09-01", 10000, 0)
			// A trigger returning NULL silently skips that row's update, so matchTransfers sees zero rows affected.
			if _, err := db.Exec(`CREATE FUNCTION skip_transfer() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$;
				CREATE TRIGGER skip_transfer BEFORE UPDATE OF transfer_id ON transactions
				FOR EACH ROW WHEN (OLD.id='` + blocked + `') EXECUTE FUNCTION skip_transfer()`); err != nil {
				t.Fatal(err)
			}
			tx, err := db.BeginTx(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := matchTransfers(context.Background(), tx); err == nil {
				tx.Rollback()
				t.Fatal("expected zero-row update error")
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"out", "in"} {
				if peer := transferPeer(t, db, id); peer.Valid {
					t.Fatalf("%s transfer_id = %v after rollback", id, peer)
				}
			}
		})
	}
}

func TestUnpairTransfer(t *testing.T) {
	db := transferDB(t)
	t.Setenv("BACKUP_DIR", filepath.Join(t.TempDir(), "backups"))
	transferRow(t, db, "out", "checking", "2026-09-01", -10000, 0)
	transferRow(t, db, "in", "savings", "2026-09-03", 10000, 0)
	runTransferMatch(t, db)
	(&app{db: db}).call(t, "DELETE", "/api/transactions/out/transfer", nil, 200, nil)
	for _, id := range []string{"out", "in"} {
		if peer := transferPeer(t, db, id); peer.Valid {
			t.Fatalf("%s transfer_id = %v after unpair", id, peer)
		}
	}
	// The unpaired rows stay unpaired when matching runs again.
	runTransferMatch(t, db)
	for _, id := range []string{"out", "in"} {
		if peer := transferPeer(t, db, id); peer.Valid {
			t.Fatalf("%s transfer_id = %v after rematch", id, peer)
		}
	}
	// A backup and restore keep the flag on both rows.
	path := makeBackup(t, db)
	dst, err := openTestDB(t)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restoreLocked(context.Background(), dst, path); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"out", "in"} {
		var flag bool
		if err := dst.QueryRow(`SELECT no_transfer FROM transactions WHERE id=$1`, id).Scan(&flag); err != nil || !flag {
			t.Fatalf("%s no_transfer after restore: %v %v", id, flag, err)
		}
	}
}

// TestTransferBrokerageWithdrawal checks that ordinary withdrawals named with transfer words pair from an
// investment account to a depository account, and that existing pairs keep their transfer_id across a rematch.
func TestTransferBrokerageWithdrawal(t *testing.T) {
	withBrokerage := func(t *testing.T) *sql.DB {
		t.Helper()
		db := transferDB(t)
		if _, err := db.Exec(`INSERT INTO accounts(id,item_id,name,guessed_type) VALUES
			('brk','item','Fabrikam Brokerage','investment')`); err != nil {
			t.Fatal(err)
		}
		return db
	}
	transferNamed := func(t *testing.T, db *sql.DB, id, account, date, name string, amount int64) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO transactions(id,account_id,date,amount,name,pending) VALUES($1,$2,$3,$4,$5,false)`, id, account, date, amount, name); err != nil {
			t.Fatal(err)
		}
	}

	for _, name := range []string{
		"Tfr to Checking",
		"Transfer to Checking",
		"Electronic Funds Transfer Paid",
		"WIRE OUT",
		"ACH Withdrawal",
		"EFT to bank",
		"Partial distribution",
		"Disbursement",
		"Direct Debit",
	} {
		t.Run(name, func(t *testing.T) {
			db := withBrokerage(t)
			transferNamed(t, db, "out", "brk", "2026-09-01", name, -500000)
			transferNamed(t, db, "in", "checking", "2026-09-02", name, 500000)
			runTransferMatch(t, db)
			for id, want := range map[string]string{"out": "in", "in": "out"} {
				if peer := transferPeer(t, db, id); !peer.Valid || peer.String != want {
					t.Fatalf("%s transfer_id = %v, want %s", id, peer, want)
				}
			}
		})
	}

	t.Run("keeps existing pair", func(t *testing.T) {
		db := withBrokerage(t)
		transferNamed(t, db, "out", "brk", "2026-09-01", "Tfr to Checking", -500000)
		transferNamed(t, db, "in", "checking", "2026-09-02", "Tfr to Checking", 500000)
		if _, err := db.Exec(`UPDATE transactions SET transfer_id=CASE id WHEN 'out' THEN 'in' ELSE 'out' END`); err != nil {
			t.Fatal(err)
		}
		runTransferMatch(t, db)
		for id, want := range map[string]string{"out": "in", "in": "out"} {
			if peer := transferPeer(t, db, id); !peer.Valid || peer.String != want {
				t.Fatalf("%s transfer_id = %v, want %s", id, peer, want)
			}
		}
	})
}
