package main

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"time"
)

// applyRules sets rule_category on every transaction without a manual category: the matching rule, else the
// "remembered" category of its merchant, else ”. Precedence: manual > rule > merchant category > uncategorized.
// When several rules match, the longest pattern wins (the most specific), then the oldest rule. Matching is
// case-insensitive (lower() folds per the database locale). Each name and pattern is lowercased once, and only rows
// whose category changes are written, so a sync doesn't rewrite every transaction.
func applyRules(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}) error {
	_, err := db.ExecContext(ctx, `WITH r AS MATERIALIZED (SELECT lower(pattern) p,category,length(pattern) l,id FROM rules),
		t AS (SELECT id,lower(COALESCE(NULLIF(merchant,''),name)) n,merchant_key FROM transactions WHERE user_category=''),
		c AS (SELECT t.id,COALESCE(NULLIF((SELECT r.category FROM r WHERE strpos(t.n,r.p)>0 ORDER BY r.l DESC,r.id LIMIT 1),''),
			(SELECT category FROM merchant_roots WHERE key=t.merchant_key),'') cat FROM t)
		UPDATE transactions SET rule_category=c.cat FROM c WHERE transactions.id=c.id AND transactions.rule_category<>c.cat`)
	return err
}

// transferWindow is how far apart the two sides of a transfer may be dated. Five days, because banks date a card
// payment or a brokerage move by different conventions (Monarch's history showed 4-day gaps); the amounts must
// still match to the cent, in opposite directions, between two of your accounts.
const transferWindow = 5 * 24 * time.Hour

// notATransferSide marks rows that are never a transfer side, even with a matching opposite amount within the
// window in another account: a charge on a credit card account (a card payment is the inflow side, never the
// charge), and inside investment (or other) accounts dividends, interest, buys and reinvestments — money earned
// or moved within the account, not moved between own accounts. A SimpleFIN reinvested dividend arrives as the
// same name, date and amount with opposite signs in the account; both halves count. An outflow only pairs when
// its name marks it as money leaving to your own accounts: contribution, funds received, withdrawal, restricted
// stock, stock purchase plan, journal, conversion, or a transfer word — TFR, TRANSFER, WIRE, ACH, EFT,
// DISBURSEMENT, DISTRIBUTION, DIRECT DEBIT (whole words, short ones delimited by Postgres \m/\M boundaries so
// they never match inside a fund name). Pay-ins stay eligible: "CASH", "FUNDS RECEIVED", "JOURNAL ...",
// conversions, withdrawals, and payments into a card. tx, acct are
// the SQL names of the transactions row and its joined accounts row.
func notATransferSide(tx, acct string) string {
	return fmt.Sprintf(`((%[2]s.type='credit' AND %[1]s.amount<0)
		OR (%[2]s.type IN ('investment','other') AND (
			%[1]s.name ~* 'dividend|interest|bank int\M|capital gain'
			OR (%[1]s.amount<0 AND %[1]s.name !~* 'contribution|funds received|withdrawal|restricted stock|stock purchase plan|journal|conversion|\mtfr\M|\mtransfer\M|\mwire\M|\mach\M|\meft\M|disbursement|distribution|direct debit')
			OR EXISTS (SELECT 1 FROM transactions o WHERE o.id<>%[1]s.id AND o.account_id=%[1]s.account_id
				AND o.date=%[1]s.date AND o.name=%[1]s.name AND o.amount=-%[1]s.amount))))`, tx, acct)
}

// unpairRoutes serves undoing a wrong transfer match: DELETE clears transfer_id on both rows and sets
// no_transfer, so matchTransfers never pairs them again.
func (a *app) unpairRoutes(mux *http.ServeMux) {
	mux.HandleFunc("DELETE /api/transactions/{id}/transfer", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		result, err := a.db.ExecContext(r.Context(), `WITH target AS (SELECT transfer_id FROM transactions WHERE id=$1 AND transfer_id IS NOT NULL)
			UPDATE transactions SET transfer_id=NULL,no_transfer=true WHERE id=$1 OR id=(SELECT transfer_id FROM target)`, id)
		if err != nil {
			apiError(w, err)
			return
		}
		if n, err := result.RowsAffected(); err != nil || n == 0 {
			jsonResponse(w, 404, map[string]string{"error": "transaction is not a matched transfer"})
			return
		}
		jsonResponse(w, 200, map[string]any{"id": id, "transfer": false})
	})
}

// matchTransfers pairs transactions that move money between own accounts and sets their transfer_id.
func matchTransfers(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `UPDATE transactions t SET transfer_id=NULL
		WHERE t.transfer_id IS NOT NULL AND (NOT EXISTS (SELECT 1 FROM transactions o WHERE o.id=t.transfer_id)
			OR EXISTS (SELECT 1 FROM transactions p JOIN accounts pa ON pa.id=p.account_id
				WHERE p.id IN (t.transfer_id,t.id) AND `+notATransferSide("p", "pa")+`))`); err != nil {
		return err
	}

	type candidate struct {
		id, account string
		date        time.Time
		amount      int64
	}

	// ponytail: scan all unmatched transactions; limit to recent dates if personal-scale history makes sync slow.
	rows, err := tx.QueryContext(ctx, `SELECT t.id,t.account_id,t.date,t.amount FROM transactions t
		JOIN accounts a ON a.id=t.account_id
		WHERE NOT t.pending AND t.transfer_id IS NULL AND NOT t.no_transfer AND NOT `+notATransferSide("t", "a")+` ORDER BY t.date,t.id`)
	if err != nil {
		return err
	}
	var candidates []candidate
	inflows := make(map[int64][]int)
	var outflows []int
	for rows.Next() {
		var c candidate
		var date string
		if err := rows.Scan(&c.id, &c.account, &date, &c.amount); err != nil {
			rows.Close()
			return err
		}
		c.date, err = time.Parse("2006-01-02", date)
		if err != nil {
			rows.Close()
			return fmt.Errorf("transfer %s date: %w", c.id, err)
		}
		index := len(candidates)
		candidates = append(candidates, c)
		if c.amount > 0 {
			inflows[c.amount] = append(inflows[c.amount], index)
		} else if c.amount < 0 {
			outflows = append(outflows, index)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}

	stmt, err := tx.PrepareContext(ctx, `UPDATE transactions SET transfer_id=$1 WHERE id=$2 AND transfer_id IS NULL`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	matched := make([]bool, len(candidates))
	for _, outIndex := range outflows {
		out := candidates[outIndex]
		bestIndex := -1
		bestDiff := transferWindow + 1
		for _, inIndex := range inflows[-out.amount] {
			in := candidates[inIndex]
			if matched[inIndex] || in.account == out.account {
				continue
			}
			diff := out.date.Sub(in.date)
			if diff < 0 {
				diff = -diff
			}
			if diff <= transferWindow && diff < bestDiff {
				bestIndex, bestDiff = inIndex, diff
			}
		}
		if bestIndex < 0 {
			continue
		}
		matched[bestIndex] = true
		in := candidates[bestIndex]
		result, err := stmt.ExecContext(ctx, in.id, out.id)
		if err != nil {
			return err
		}
		if affected, err := result.RowsAffected(); err != nil || affected != 1 {
			return fmt.Errorf("update transfer %s: affected %d rows: %v", out.id, affected, err)
		}
		result, err = stmt.ExecContext(ctx, out.id, in.id)
		if err != nil {
			return err
		}
		if affected, err := result.RowsAffected(); err != nil || affected != 1 {
			return fmt.Errorf("update transfer %s: affected %d rows: %v", in.id, affected, err)
		}
	}
	return nil
}
