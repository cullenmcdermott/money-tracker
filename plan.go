package main

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The Plan page: a yearly forecast, in today's dollars, of the money in the owner's cash and investment
// accounts, built from their own last 12 months, balances and contributions (planBaseline), plus whatever they
// change (planDoc), projected by project().

type planAccount struct {
	ID             string  `json:"id"`
	Name           string  `json:"name"`
	Institution    string  `json:"institution"`
	Type           string  `json:"type"`
	Balance        int64   `json:"balance"`
	Include        bool    `json:"include"`
	Bucket         string  `json:"bucket"` // cash, taxable, pretax or roth
	Growth         float64 `json:"growth"` // nominal yearly %, before inflation
	Contribution   int64   `json:"contribution"`
	PenaltyFreeAge float64 `json:"penalty_free_age"` // withdrawals before this age pay the early penalty (pre-tax and Roth)
	// What the data shows behind Contribution and Growth, a year: Deposits (payroll and other money from outside
	// the owner's accounts) and ESPP sales make up Contribution; RSU vest sales, unclear stock sales and moves
	// between own accounts are left out of it; Interest, paid into a cash account, sets its Growth.
	Deposits int64 `json:"deposits"`
	ESPP     int64 `json:"espp"` // with RSU, the stock pay
	RSU      int64 `json:"rsu"`
	Unclear  int64 `json:"unclear"`
	Internal int64 `json:"internal"`
	Interest int64 `json:"interest"`
	// HasCost is true when at least one synced holding carries a cost: a taxable withdrawal from the account is
	// taxed on the share above that basis, not the 80% assumption.
	HasCost bool `json:"has_cost"`
}

// planBaseline is what the data says, before the owner changes anything. Amounts in cents.
type planBaseline struct {
	Months   int   `json:"months"`         // complete months behind the averages, up to 12
	Income   int64 `json:"income_monthly"` // without interest, which is in the accounts' growth
	Spending int64 `json:"spending_monthly"`
	Interest int64 `json:"interest_monthly"`
	Unvested int64 `json:"unvested"`
	Paired   int64 `json:"paired"` // a year moved between cash and investment accounts without matching as a transfer
	Stock    int64 `json:"stock_yearly"`
	// The investment account most of the money moved from cash accounts went to: where the surplus goes.
	SurplusAccount string `json:"surplus_account"`
	// The largest sources behind Income, a year each, so the owner can leave out pay that has stopped or money
	// that came from their own accounts.
	IncomeSources []planSource            `json:"income_sources"`
	UnclearSales  []planEquitySale        `json:"unclear_sales"` // stock sales tied to neither an RSU vest nor an ESPP purchase
	Accounts      []planAccount           `json:"accounts"`
	allocs        map[string]allocation   // each account's holdings by class, for the plan's market swing
	costs         map[string]accountCosts // each account's synced holdings, for the tax on a withdrawal
}

type planSource struct {
	Name    string `json:"name"`
	Amount  int64  `json:"amount"` // a year
	Count   int    `json:"count"`
	Last    string `json:"last"`    // date of the latest deposit
	Stopped bool   `json:"stopped"` // none in the last 3 months: left out of income unless the owner counts it
}

type planEquitySale struct {
	AccountID string `json:"account_id"`
	Date      string `json:"date"`
	Name      string `json:"name"`
	Amount    int64  `json:"amount"`
}

var (
	rothName   = regexp.MustCompile(`(?i)roth`)
	pretaxName = regexp.MustCompile(`(?i)401 ?\(?k\)?|403 ?\(?b\)?|457|\bira\b|\bsep\b|\bsimple\b|\btsp\b|pension|\bhsa\b`)
	hsaName    = regexp.MustCompile(`(?i)\bhsa\b`)
	savingName = regexp.MustCompile(`(?i)saving|money market|\bcd\b`)
	// Interest paid into a cash account, the same words investment_activity reads as income.
	interestName = regexp.MustCompile(`(?i)dividend|interest|bank int\b`)
)

// Contributions into investment accounts, by what their names say; these mirror the words the
// investment_activity view lets through as contributions. Moves between the owner's own accounts aren't new
// money; RSU vests and ESPP purchases arrive as $0 share deposits whose value enters with a later share sale.
var (
	internalName = regexp.MustCompile(`(?i)journal|conversion|withdrawal`)
	esppName     = regexp.MustCompile(`(?i)stock purchase`)
	rsuName      = regexp.MustCompile(`(?i)restricted stock`)
	saleName     = regexp.MustCompile(`(?i)sharesale`)
)

// guessPlanAccount fills an account's defaults from its type and name: cash and investment accounts are in,
// everything else (cards, loans, property) out. A cash account that pays interest grows at the rate it paid on
// its average balance, avg.
func guessPlanAccount(ac *planAccount, avg int64) {
	ac.Include = ac.Type == "depository" || ac.Type == "investment"
	ac.Bucket, ac.Growth, ac.PenaltyFreeAge = "cash", 0, 59.5
	switch {
	case ac.Type != "investment":
		if ac.Interest > 0 && avg > 0 {
			ac.Growth = math.Round(float64(ac.Interest)/float64(avg)*200) / 2
		} else if ac.Interest == 0 && savingName.MatchString(ac.Name) {
			ac.Growth = 2
		}
	case rothName.MatchString(ac.Name):
		ac.Bucket, ac.Growth = "roth", planDefault.Growth
	case pretaxName.MatchString(ac.Name):
		ac.Bucket, ac.Growth = "pretax", planDefault.Growth
		if hsaName.MatchString(ac.Name) {
			ac.PenaltyFreeAge = 65
		}
	default:
		ac.Bucket, ac.Growth = "taxable", planDefault.Growth
	}
}

// contribRow is one contribution into an investment account, from investment_activity.
type contribRow struct {
	account, date, name string
	amount              int64
	id                  string
}

// classifyContributions sorts each account's contributions dated from on into deposits, ESPP, RSU, unclear
// and internal, as totals over the window. rows run in date order and may start before from, so a share sale
// early in the window still finds the vest or purchase it came from.
func classifyContributions(rows []contribRow, from string, paired map[string]bool) (sums map[string]*planAccount, unclear []planEquitySale) {
	sums = map[string]*planAccount{}
	// The dates of each account's $0 deposits by kind, over all history.
	deps := map[string]map[string][]string{}
	for _, r := range rows {
		if internalName.MatchString(r.name) || paired[r.id] {
			continue
		}
		k := ""
		if esppName.MatchString(r.name) {
			k = "espp"
		} else if rsuName.MatchString(r.name) {
			k = "rsu"
		}
		if k != "" {
			if deps[r.account] == nil {
				deps[r.account] = map[string][]string{}
			}
			deps[r.account][k] = append(deps[r.account][k], r.date)
		}
	}
	// In an account with both kinds a sale belongs to a deposit in the week up to it, if only one kind made one.
	// ponytail: 7 days is a guess (selling at vest settles within days); widen it if sales of one grant regularly
	// land later, or drop it once the feed says which lot a sale closed.
	inWeek := func(dates []string, sale string) bool {
		d, err := time.Parse(time.DateOnly, sale)
		lo := d.AddDate(0, 0, -7).Format(time.DateOnly)
		return err == nil && slices.ContainsFunc(dates, func(x string) bool { return x >= lo && x <= sale })
	}
	for _, r := range rows {
		kind := "deposit"
		switch {
		case internalName.MatchString(r.name), paired[r.id]:
			kind = "internal"
		case esppName.MatchString(r.name):
			kind = "espp"
		case rsuName.MatchString(r.name):
			kind = "rsu"
		case saleName.MatchString(r.name):
			k := deps[r.account]
			e, v := inWeek(k["espp"], r.date), inWeek(k["rsu"], r.date)
			switch {
			case len(k["rsu"]) > 0 && len(k["espp"]) == 0:
				kind = "rsu"
			case len(k["espp"]) > 0 && len(k["rsu"]) == 0:
				kind = "espp"
			case e && !v:
				kind = "espp"
			case v && !e:
				kind = "rsu"
			default:
				kind = "unclear"
			}
		}
		if r.date < from {
			continue
		}
		s := sums[r.account]
		if s == nil {
			s = &planAccount{}
			sums[r.account] = s
		}
		switch kind {
		case "deposit":
			s.Deposits += r.amount
		case "espp":
			s.ESPP += r.amount
		case "rsu":
			s.RSU += r.amount
		case "internal":
			s.Internal += max(r.amount, 0)
		case "unclear":
			s.Unclear += r.amount
			unclear = append(unclear, planEquitySale{AccountID: r.account, Date: r.date, Name: r.name, Amount: r.amount})
		}
	}
	return sums, unclear
}

// planPairs pairs transactions the transfer matcher missed: one in a cash account (depository, credit) and one in
// an investment account, opposite amounts, up to 10 days apart. They return the ids paired and the cash side's
// total (positive) dated in [from, to). Like matchTransfers it is greedy: each outflow, in date order, takes the
// closest unused inflow. It only keeps the plan from counting a move twice; transfer_id is not set.
// ponytail: 10 days (matchTransfers uses 5) is wider because a wrong pair here only drops money from the plan's
// averages; widen it if real moves land later.
func (a *app) planPairs(ctx context.Context, from, to string) (map[string]bool, int64, error) {
	const days = 10
	f, _ := time.Parse(time.DateOnly, from)
	t, _ := time.Parse(time.DateOnly, to)
	rows, err := a.db.QueryContext(ctx, `SELECT t.id,t.date,t.amount,a.type IN ('depository','credit') FROM transactions t JOIN accounts a ON a.id=t.account_id
		WHERE t.transfer_id IS NULL AND NOT t.pending AND t.amount<>0 AND a.type IN ('depository','credit','investment','other') AND t.date>=$1 AND t.date<$2 ORDER BY t.date,t.id`,
		f.AddDate(0, 0, -days).Format(time.DateOnly), t.AddDate(0, 0, days).Format(time.DateOnly))
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	type tx struct {
		id     string
		date   time.Time
		amount int64
		cash   bool
	}
	var all []tx
	for rows.Next() {
		var x tx
		var d string
		if err := rows.Scan(&x.id, &d, &x.amount, &x.cash); err != nil {
			return nil, 0, err
		}
		if x.date, err = time.Parse(time.DateOnly, d); err != nil {
			return nil, 0, err
		}
		all = append(all, x)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	inflows := map[int64][]int{}
	for i, x := range all {
		if x.amount > 0 {
			inflows[x.amount] = append(inflows[x.amount], i)
		}
	}
	paired, moved := map[string]bool{}, int64(0)
	for _, o := range all {
		if o.amount > 0 || paired[o.id] {
			continue
		}
		best := -1
		for _, i := range inflows[-o.amount] {
			c := all[i]
			gap := c.date.Sub(o.date).Abs()
			if c.cash == o.cash || paired[c.id] || gap > days*24*time.Hour {
				continue
			}
			if best < 0 || gap < all[best].date.Sub(o.date).Abs() {
				best = i
			}
		}
		if best < 0 {
			continue
		}
		paired[o.id], paired[all[best].id] = true, true
		c := o
		if !o.cash {
			c = all[best]
		}
		if !c.date.Before(f) && c.date.Before(t) {
			moved += max(c.amount, -c.amount)
		}
	}
	return paired, moved, nil
}

func (a *app) planBaseline(ctx context.Context, today time.Time) (planBaseline, error) {
	b := planBaseline{Accounts: []planAccount{}, IncomeSources: []planSource{}, UnclearSales: []planEquitySale{}}
	cur := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
	var first sql.NullString
	if err := a.db.QueryRowContext(ctx, `SELECT MIN(date) FROM cashflow`).Scan(&first); err != nil {
		return b, err
	}
	if first.Valid {
		f, _ := time.Parse("2006-01", first.String[:7])
		b.Months = min(12, (cur.Year()-f.Year())*12+int(cur.Month()-f.Month()))
	}
	from, to := cur.AddDate(0, -max(b.Months, 0), 0).Format(time.DateOnly), cur.Format(time.DateOnly)
	yearly := func(sum int64) int64 { return sum * 12 / int64(max(b.Months, 1)) }
	var in, moved int64
	var paired map[string]bool
	bySource := map[string]*planSource{}
	// Interest paid into each account by source: it's left out of income when the account's growth carries it.
	interest := map[string]map[string]*planSource{}
	if b.Months > 0 {
		var err error
		if paired, moved, err = a.planPairs(ctx, from, to); err != nil {
			return b, err
		}
		b.Paired = yearly(moved)
		rows, err := a.db.QueryContext(ctx, `SELECT id,account_id,amount,date::text,COALESCE(NULLIF(merchant,''),name),name,refund FROM cashflow WHERE date>=$1 AND date<$2`, from, to)
		if err != nil {
			return b, err
		}
		var out int64
		for rows.Next() {
			var id, acct, date, name, raw string
			var amount int64
			var refund bool
			if err := rows.Scan(&id, &acct, &amount, &date, &name, &raw, &refund); err != nil {
				rows.Close()
				return b, err
			}
			switch {
			case paired[id]:
			case amount < 0 || refund: // a refund is money out coming back in: it lowers spending, and is not income
				out -= amount
			case interestName.MatchString(name) || interestName.MatchString(raw): // "Interest Paid" from a merchant named for the bank
				if interest[acct] == nil {
					interest[acct] = map[string]*planSource{}
				}
				addSource(interest[acct], name, amount, date)
			default:
				in += amount
				addSource(bySource, name, amount, date)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return b, err
		}
		b.Spending = out / int64(b.Months)
	}
	// Average balance over the same months, so a drawn-down account's interest isn't read against what is left.
	avgBal := map[string]int64{}
	brows, err := a.db.QueryContext(ctx, `SELECT account_id,AVG(current)::float8 FROM balances WHERE date>=$1 AND date<$2 GROUP BY account_id`, from, to)
	if err != nil {
		return b, err
	}
	for brows.Next() {
		var id string
		var avg float64
		if err := brows.Scan(&id, &avg); err != nil {
			brows.Close()
			return b, err
		}
		avgBal[id] = int64(avg)
	}
	brows.Close()
	if err := brows.Err(); err != nil {
		return b, err
	}
	// Contributions that came from outside the owner's accounts (payroll, ESPP); a matched transfer from checking
	// is already counted as cash-flow surplus. All history is read so a sale can find its vest or purchase.
	var crows []contribRow
	rows, err := a.db.QueryContext(ctx, `SELECT ia.account_id,ia.date,ia.name,ia.amount,ia.id FROM investment_activity ia JOIN transactions t ON t.id=ia.id
		WHERE ia.kind='contribution' AND t.transfer_id IS NULL AND ia.date<$1 ORDER BY ia.account_id,ia.date,ia.id`, to)
	if err != nil {
		return b, err
	}
	for rows.Next() {
		var r contribRow
		if err := rows.Scan(&r.account, &r.date, &r.name, &r.amount, &r.id); err != nil {
			rows.Close()
			return b, err
		}
		crows = append(crows, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return b, err
	}
	sums, unclear := map[string]*planAccount{}, []planEquitySale(nil)
	if b.Months > 0 {
		sums, unclear = classifyContributions(crows, from, paired)
	}
	b.UnclearSales = append(b.UnclearSales, unclear...)
	rows, err = a.db.QueryContext(ctx, `SELECT id,name,institution,type,COALESCE(current,0) FROM accounts ORDER BY institution,name`)
	if err != nil {
		return b, err
	}
	defer rows.Close()
	for rows.Next() {
		var ac planAccount
		if err := rows.Scan(&ac.ID, &ac.Name, &ac.Institution, &ac.Type, &ac.Balance); err != nil {
			return b, err
		}
		if s := sums[ac.ID]; s != nil {
			ac.Deposits, ac.ESPP, ac.RSU = max(yearly(s.Deposits), 0), max(yearly(s.ESPP), 0), max(yearly(s.RSU), 0)
			ac.Unclear, ac.Internal = max(yearly(s.Unclear), 0), yearly(s.Internal)
		}
		avg, ok := avgBal[ac.ID]
		if !ok {
			avg = ac.Balance
		}
		var paid int64
		for _, s := range interest[ac.ID] {
			paid += s.Amount
		}
		// ponytail: 6% a year is the ceiling on plausible cash interest; adjust if rates go higher. Above it, or
		// outside a deposit account, the money is a dividend or refund from somewhere else: it stays income.
		if ac.Type == "depository" && avg > 0 && float64(yearly(paid))/float64(avg) <= 0.06 {
			ac.Interest = yearly(paid)
			b.Interest += paid
		} else {
			for name, s := range interest[ac.ID] {
				in += s.Amount
				if bySource[name] == nil {
					bySource[name] = &planSource{Name: name}
				}
				bySource[name].Amount += s.Amount
				bySource[name].Count += s.Count
				bySource[name].Last = max(bySource[name].Last, s.Last)
			}
		}
		guessPlanAccount(&ac, avg)
		// Stock sales are pay, sold as they vest and moved out: they count as stock pay, not as saving.
		ac.Contribution = ac.Deposits
		b.Stock += ac.RSU + ac.ESPP
		b.Accounts = append(b.Accounts, ac)
	}
	if err := rows.Err(); err != nil {
		return b, err
	}
	if b.Months > 0 {
		b.Income, b.Interest = in/int64(b.Months), b.Interest/int64(b.Months)
	}
	// ponytail: "stopped" is no deposit in the 3 months before the window ends; a quarterly or yearly payer reads as
	// stopped too, which the owner can undo by counting it.
	recent := cur.AddDate(0, -3, 0).Format(time.DateOnly)
	for _, s := range bySource {
		b.IncomeSources = append(b.IncomeSources, planSource{s.Name, yearly(s.Amount), s.Count, s.Last, s.Last < recent})
	}
	slices.SortFunc(b.IncomeSources, func(x, y planSource) int {
		return cmp.Or(cmp.Compare(y.Amount, x.Amount), strings.Compare(x.Name, y.Name))
	})
	b.IncomeSources = b.IncomeSources[:min(len(b.IncomeSources), 10)]
	if err := a.db.QueryRowContext(ctx, `SELECT t.account_id FROM transactions t JOIN transactions o ON o.id=t.transfer_id
		JOIN accounts a ON a.id=t.account_id JOIN accounts oa ON oa.id=o.account_id
		WHERE a.type='investment' AND oa.type IN ('depository','credit') AND t.amount>0 AND t.date>=$1 AND t.date<$2
		GROUP BY t.account_id ORDER BY SUM(t.amount) DESC,t.account_id LIMIT 1`, from, to).Scan(&b.SurplusAccount); err != nil && err != sql.ErrNoRows {
		return b, err
	}
	// Every caller gets the holdings: the plan routes for the market swing and the taxable basis, snapshotPlan
	// for the unvested stock.
	b.allocs, b.Unvested, b.costs, err = a.planHoldings(ctx)
	if err != nil {
		return b, err
	}
	for i, ac := range b.Accounts {
		b.Accounts[i].HasCost = b.costs[ac.ID].HasCost
	}
	return b, nil
}

func addSource(m map[string]*planSource, name string, amount int64, date string) {
	if m[name] == nil {
		m[name] = &planSource{Name: name}
	}
	m[name].Amount += amount
	m[name].Count++
	m[name].Last = max(m[name].Last, date)
}

// accountCosts is one account's synced holdings for the plan's taxable-basis tax. Cost sums the positions with
// a known cost; Cash is the value of the cost-less cash and money market positions, which are all basis; Guess
// is the value of the other cost-less positions, whose gains Monarch assumes to be 80% of their value. HasCost
// is true when at least one position carried a cost; an account without one keeps the flat 80% assumption.
type accountCosts struct {
	Cost, Cash, Guess int64
	HasCost           bool
}

// cashSplit is the split of cash and money market funds: all of it cash.
var cashSplit = [5]int{0, 0, 0, 10000, 0}

// planHoldings reads every holding: the unvested stock pay, each account's invested value by class, split as
// on the Investments page, for the plan's market swing, and each account's cost of the positions with one.
func (a *app) planHoldings(ctx context.Context) (map[string]allocation, int64, map[string]accountCosts, error) {
	classes, err := a.fundClasses(ctx)
	if err != nil {
		return nil, 0, nil, err
	}
	now := time.Now()
	rows, err := a.db.QueryContext(ctx, `SELECT account_id,raw FROM holdings`)
	if err != nil {
		return nil, 0, nil, err
	}
	defer rows.Close()
	allocs := map[string]allocation{}
	costs := map[string]accountCosts{}
	var unvested int64
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, 0, nil, err
		}
		p, ok := parseHolding(raw)
		if !ok {
			continue
		}
		if p.Unvested {
			unvested += p.Value
			continue
		}
		cl := classify(p, classes, now)
		al := allocs[id]
		al.add(p.Value, cl)
		allocs[id] = al
		c := costs[id]
		switch {
		case p.Cost != nil:
			c.Cost += *p.Cost
			c.HasCost = true
		case cl != nil && cl.Split == cashSplit:
			c.Cash += p.Value // a money market fund's whole value is basis
		default:
			c.Guess += p.Value // no cost and not cash: the 80%-of-gains assumption follows it
		}
		costs[id] = c
	}
	return allocs, unvested, costs, rows.Err()
}

// marketSwing is the yearly swing of the plan's market paths: stock (US and international) at 18%, bonds at
// 6% and cash at 0, weighted by value; unclassified and "other" holdings count as stock. Weighting the classes
// in proportion to value assumes stock and bonds move together, which makes a mixed portfolio's swing come out
// higher than it really is — the cautious direction. An all-cash plan has no swing.
func marketSwing(al allocation) float64 {
	total := float64(al.USStock + al.IntlStock + al.Bonds + al.Cash + al.Other + al.Unclassified)
	if total == 0 {
		return 0
	}
	return (0.18*float64(al.USStock+al.IntlStock+al.Other+al.Unclassified) + 0.06*float64(al.Bonds)) / total
}

// planEvent is a life event. One-time: expense or income in Year. Yearly changes: spending or earning, by
// Amount a year from Year through Until (0 = to the end). Amounts in cents, in today's dollars.
type planEvent struct {
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Year   int    `json:"year"`
	Until  int    `json:"until,omitempty"`
	Amount int64  `json:"amount"`
}

// projAccount is one included account as the projection sees it.
type projAccount struct {
	ID           string
	Bucket       string
	Balance      int64
	Growth       float64 // nominal %
	Contribution int64   // a year, until retirement
	// FromData is the account's own contribution from the data, a year: a what-if above it is new money on top
	// of the surplus and comes out of it, so the same pay isn't saved twice.
	FromData        int64
	PenaltyFreeAge float64
}

// planStockIn is stock pay: RSU and ESPP shares sold as they vest, after the shares withheld for tax, while working.
type planStockIn struct {
	Yearly      int64   `json:"yearly"`
	Until       string  `json:"until"`   // retire (new grants keep coming), granted (only the unvested stock) or none
	Granted     int64   `json:"granted"` // the unvested stock after tax: all "granted" pays out
	AfterTaxPct float64 `json:"after_tax_pct"`
}

// planInputs is every number the projection uses, already resolved from the data, defaults and the owner's
// changes. Monthly amounts in cents; rates in %.
type planInputs struct {
	BirthYear, StartYear, RetireAge, EndAge, SSAge, MortgageLastYear int
	Elapsed                                                          float64 // share of StartYear already past: in the balances, so not projected again
	Income, Spending, SSMonthly, RetireExtra, HealthBefore65         int64
	MortgageMonthly                                                  int64
	RetireSpendPct, Inflation, ExtraGrowth                           float64
	SurplusAccount                                                   string // "" = Extra savings
	Accounts                                                         []projAccount
	Events                                                           []planEvent
	Stock                                                            planStockIn
	SS                                                               planSS
	// Swing is the yearly market swing the market paths use, worked out from the included accounts' holdings.
	Swing float64
	// Returns multiplies each year's growth factor of the investment accounts (a market path); nil = steady.
	Returns []float64
	// Costs holds each taxable account's synced cost basis, for the tax on a withdrawal; an account left out
	// keeps the 80% gain assumption.
	Costs map[string]accountCosts
}

type planYear struct {
	Year          int   `json:"year"`
	Age           int   `json:"age"`
	Income        int64 `json:"income"`
	Spending      int64 `json:"spending"`
	Contributions int64 `json:"contributions"`
	Withdrawn     int64 `json:"withdrawn"` // before tax and penalty
	Taxes         int64 `json:"taxes"`
	Shortfall     int64 `json:"shortfall"` // spending left unpaid once every account is empty
	Assets        int64 `json:"assets"`    // at the end of the year
}

// Flat tax rate on a withdrawal by bucket, Monarch's defaults. A taxable withdrawal is taxed on its gain share
// alone: the synced holdings' cost when there is one, else 80% of it being gains.
var withdrawTax = map[string]float64{"cash": 0, "taxable": 0.15, "pretax": 0.20, "roth": 0}

const earlyPenalty = 0.10

// project runs the plan year by year in today's dollars (every rate made real by inflation). Each year:
// income and events, then contributions, then the surplus saved or the shortfall withdrawn (extra savings,
// cash, taxable, pre-tax, Roth, grossed up for tax and the early penalty), then growth on the starting
// balance plus half the year's flow. runOut is the age the money doesn't recover from, from which every year
// to the end is short or assets stay at 0, 0 if none; a gap the plan recovers from is not a run-out.
func project(in planInputs) (years []planYear, runOut int) {
	real := func(g float64) float64 { return (1+g/100)/(1+in.Inflation/100) - 1 }
	type pot struct {
		bal, flow      float64
		basis          float64 // a taxable account's cost basis; withdrawals take their share of it, growth leaves it
		hasCost        bool    // the brokerage sent a cost for some holding: its basis is tracked, else the 80% assumption
		rate, tax      float64
		penaltyFreeAge float64
		bucket         string
	}
	pots := []*pot{{rate: real(in.ExtraGrowth), bucket: "extra"}} // Extra savings
	surplus := pots[0]
	for _, ac := range in.Accounts {
		p := &pot{bal: float64(ac.Balance), rate: real(ac.Growth), tax: withdrawTax[ac.Bucket], penaltyFreeAge: ac.PenaltyFreeAge, bucket: ac.Bucket}
		// A taxable account with synced holdings knows its cost basis; contributions and the surplus add to it and
		// growth leaves it alone, so a withdrawal's gain share is what's above the basis. Cost-less cash and money
		// market holdings are all basis; the other cost-less ones are assumed 80% gains, so 20% of them is basis too.
		if ac.Bucket == "taxable" {
			if c := in.Costs[ac.ID]; c.HasCost {
				p.basis = float64(c.Cost) + float64(c.Cash) + 0.2*float64(c.Guess)
				p.hasCost = true
			}
		}
		pots = append(pots, p)
		if ac.ID == in.SurplusAccount {
			surplus = p
		}
	}
	order := []*pot{pots[0]}
	for _, b := range []string{"cash", "taxable", "pretax", "roth"} {
		for _, p := range pots[1:] {
			if p.bucket == b {
				order = append(order, p)
			}
		}
	}
	// gainShare is a pot's gain share on a withdrawal, which a taxable withdrawal is taxed on: the share of the
	// pot above its basis when the account has one (nothing, at a loss), else Monarch's 80% assumption; cash,
	// extra and Roth withdrawals are no gains, a pre-tax one's whole.
	gainShare := func(p *pot) float64 {
		if p.bal+p.flow <= 0 {
			return 0
		}
		switch p.bucket {
		case "taxable":
			if p.hasCost {
				return min(max(1-p.basis/(p.bal+p.flow), 0), 1)
			}
			return 0.8
		case "pretax":
			return 1
		}
		return 0
	}
	stockLeft := float64(in.Stock.Granted)
	for y := in.StartYear; y-in.BirthYear <= in.EndAge; y++ {
		age := y - in.BirthYear
		working := age < in.RetireAge
		// The first year is only what's left of it; one-time events in it still count in full.
		part := 1.0
		if y == in.StartYear {
			part = 1 - in.Elapsed
		}
		share := func(c int64) int64 { return int64(math.Round(float64(c) * part)) }
		py := planYear{Year: y, Age: age}
		if working {
			py.Income = share(in.Income * 12)
		}
		if age >= in.SSAge {
			py.Income += share(in.SSMonthly * 12)
		}
		py.Spending = share(in.Spending * 12)
		if !working {
			// Health care on top of today's spending: insurance bought alone until Medicare at 65, then its costs.
			health := in.RetireExtra
			if age < 65 {
				health = in.HealthBefore65
			}
			py.Spending = share(int64(math.Round(float64(in.Spending*12)*in.RetireSpendPct/100)) + health)
		}
		// Today's spending pays the mortgage; after the last payment it doesn't.
		if in.MortgageLastYear > 0 && y > in.MortgageLastYear {
			py.Spending = max(0, py.Spending-share(in.MortgageMonthly*12))
		}
		for _, e := range in.Events {
			switch yearly := y >= e.Year && (e.Until == 0 || y <= e.Until); {
			case e.Kind == "expense" && y == e.Year:
				py.Spending += e.Amount
			case e.Kind == "income" && y == e.Year:
				py.Income += e.Amount
			case e.Kind == "spending" && yearly:
				py.Spending += share(e.Amount)
			case e.Kind == "earning" && yearly:
				py.Income += share(e.Amount)
			}
		}
		// Stock pay while working; with only the granted stock, it stops when that is paid out, and what hasn't
		// vested at retirement is forfeited.
		if working && in.Stock.Until != "none" {
			pay := math.Round(float64(in.Stock.Yearly) * part)
			if in.Stock.Until == "granted" {
				pay = min(pay, stockLeft)
				stockLeft -= pay
			}
			py.Income += int64(pay)
		}
		for _, p := range pots {
			p.flow = 0
		}
		// A what-if contribution above the account's own data figure is new money on top of the surplus: it
		// comes out of the year's surplus, so the same pay isn't saved twice.
		extra := int64(0)
		if working {
			for i, ac := range in.Accounts {
				c := share(ac.Contribution)
				p := pots[i+1]
				p.flow += float64(c)
				if p.hasCost {
					p.basis += float64(c)
				}
				py.Contributions += c
				extra += max(0, c-share(ac.FromData))
			}
		}
		// What's left over goes to the surplus account, which for a taxable one is basis too.
		if net := py.Income - py.Spending - extra; net >= 0 {
			surplus.flow += float64(net)
			if surplus.hasCost {
				surplus.basis += float64(net)
			}
		} else {
			need := float64(-net)
			for _, p := range order {
				// The gain share is taxed at the bucket's rate; the early-withdrawal penalty rides on the whole take.
				t := p.tax * gainShare(p)
				if (p.bucket == "pretax" || p.bucket == "roth") && float64(age) < p.penaltyFreeAge {
					t += earlyPenalty
				}
				take := min(math.Round(need/(1-t)), p.bal+p.flow)
				if take <= 0 {
					continue
				}
				// The withdrawal takes its share of the basis with it, in proportion to what's in the account.
				p.basis = max(0, p.basis*(1-take/(p.bal+p.flow)))
				tax := math.Round(take * t)
				p.flow -= take
				py.Withdrawn += int64(take)
				py.Taxes += int64(tax)
				need = max(0, need-(take-tax))
				if need == 0 {
					break
				}
			}
			py.Shortfall = int64(math.Round(need))
		}
		for _, p := range pots {
			rate := p.rate
			if in.Returns != nil && p.bucket != "extra" && p.bucket != "cash" {
				rate = (1+rate)*in.Returns[y-in.StartYear] - 1
			}
			p.bal = max(0, p.bal+p.flow+math.Round(rate*part*(p.bal+p.flow/2)))
			py.Assets += int64(p.bal)
		}
		years = append(years, py)
	}
	// runOut is the first age the money doesn't recover from: from there on every year is short or assets stay
	// at 0. A single short year the plan recovers from is a temporary gap, not a run-out.
	for i := len(years) - 1; i >= 0 && (years[i].Shortfall > 0 || years[i].Assets == 0); i-- {
		runOut = years[i].Age
	}
	return years, runOut
}

// marketRuns replays the plan over 5,000 market paths: the share that lasts to the end, and the assets each
// year in the path one in ten does worse than. One swing from the plan's holdings (marketSwing) moves every
// investment account together, lognormal around its own growth so the middle path is the steady one. Each path
// has its own fixed seed from its index, so the same inputs give the same result every time and a what-if moves
// only by what the owner changed. The buffers are reused across paths to keep the run under 300 ms.
func marketRuns(in planInputs) (chance float64, low []int64) {
	const runs = 5000
	years := in.EndAge - (in.StartYear - in.BirthYear) + 1
	returns := make([]float64, years)
	assets := make([][]int64, max(years, 0))
	for i := range assets {
		assets[i] = make([]int64, 0, runs)
	}
	var src rand.PCG
	rng := rand.New(&src)
	lasted := 0
	for i := range runs {
		src.Seed(uint64(i), uint64(i)+1)
		for j := range returns {
			returns[j] = math.Exp(in.Swing * rng.NormFloat64())
		}
		in.Returns = returns
		py, runOut := project(in)
		if runOut == 0 {
			lasted++
		}
		for j := range py {
			assets[j] = append(assets[j], py[j].Assets)
		}
	}
	for _, a := range assets {
		slices.Sort(a)
		low = append(low, a[len(a)/10])
	}
	return float64(lasted) / runs, low
}

// planDoc is what the owner has set. A nil field means "from the data, or the default".
type planDoc struct {
	BirthYear      int      `json:"birth_year"`
	RetireAge      *int     `json:"retire_age,omitempty"`
	EndAge         *int     `json:"end_age,omitempty"`
	SSAge          *int     `json:"ss_age,omitempty"`
	SSMonthly      *int64   `json:"ss_monthly,omitempty"` // ssa.gov's estimate at 67, which assumes work until then
	RetireSpendPct *float64 `json:"retire_spend_pct,omitempty"`
	RetireExtra    *int64   `json:"retire_extra,omitempty"`     // health costs a year from 65
	HealthBefore65 *int64   `json:"health_before_65,omitempty"` // health insurance a year while retired before 65
	Inflation      *float64 `json:"inflation,omitempty"`
	Growth         *float64 `json:"growth,omitempty"` // investment accounts without their own
	Income         *int64   `json:"income_monthly,omitempty"`
	Spending       *int64   `json:"spending_monthly,omitempty"`
	// Income sources the owner counts (true) or leaves out (false); unset follows whether the source stopped.
	IncomeSources   map[string]bool           `json:"income_sources,omitempty"`
	StockYearly     *int64                    `json:"stock_yearly,omitempty"`
	StockUntil      string                    `json:"stock_until,omitempty"`      // "" = granted
	MortgageMonthly *int64                    `json:"mortgage_monthly,omitempty"` // principal and interest
	MortgageLast    *int                      `json:"mortgage_last_year,omitempty"`
	SurplusAccount  string                    `json:"surplus_account,omitempty"` // "" = where the data's moves went, "extra" = Extra savings
	Accounts        map[string]planAccountDoc `json:"accounts,omitempty"`
	Events          []planEvent               `json:"events,omitempty"`
}

type planAccountDoc struct {
	Include      *bool    `json:"include,omitempty"`
	Bucket       *string  `json:"bucket,omitempty"`
	Growth       *float64 `json:"growth,omitempty"`
	Contribution *int64   `json:"contribution,omitempty"`
}

// ssEstimate scales a benefit at full retirement age that assumes a full 35-year career (ssa.gov's, which
// assumes work until claiming) to the years worked, through the benefit formula: invert it for the career's
// average monthly earnings, take that share, apply the formula again. The 2026 bend points make a short career
// lose less than a straight scale-down. Cents, in whole dollars.
func ssEstimate(full int64, years int) int64 {
	const b1, b2 = 128600.0, 774900.0 // a month
	pia := func(a float64) float64 {
		return 0.9*math.Min(a, b1) + 0.32*math.Max(0, math.Min(a, b2)-b1) + 0.15*math.Max(0, a-b2)
	}
	p, a := float64(full), 0.0
	switch {
	case p <= 0.9*b1:
		a = p / 0.9
	case p <= pia(b2):
		a = b1 + (p-0.9*b1)/0.32
	default:
		a = b2 + (p-pia(b2))/0.15
	}
	return int64(math.Round(pia(a*float64(min(max(years, 0), 35))/35)/100)) * 100
}

// ssFactor is the share of the benefit at full retirement age (67) paid when it starts at age: 5/9% less a month
// for the 36 months before 67, 5/12% for each month before those, 2/3% more a month after 67, up to 70.
func ssFactor(age int) float64 {
	switch m := float64(age-67) * 12; {
	case m >= 0:
		return 1 + min(m, 36)*2/3/100
	case m >= -36:
		return 1 + m*5/9/100
	default:
		return 0.8 + (m+36)*5/12/100
	}
}

// Defaults: Monarch's Forecasting, except Social Security at 67 (full retirement age for anyone born after
// 1960), growth at the 6% current long-run forecasts give a stock-and-bond mix, a plan to 95 (a couple's
// one-in-five chance), and health insurance before Medicare at what an unsubsidized couple pays. Extra savings
// grow at a savings account's 2%.
var planDefault = struct {
	RetireAge      int     `json:"retire_age"`
	EndAge         int     `json:"end_age"`
	SSAge          int     `json:"ss_age"`
	SSMonthly      int64   `json:"ss_monthly"`
	RetireSpendPct float64 `json:"retire_spend_pct"`
	RetireExtra    int64   `json:"retire_extra"`
	HealthBefore65 int64   `json:"health_before_65"`
	Inflation      float64 `json:"inflation"`
	Growth         float64 `json:"growth"`
	ExtraGrowth    float64 `json:"extra_growth"`
	StockAfterTax  float64 `json:"stock_after_tax_pct"`
}{65, 95, 67, 200000, 100, 650000, 1500000, 3, 6, 2, 65}

func or[T any](p *T, def T) T {
	if p != nil {
		return *p
	}
	return def
}

// incomeFromSources is the data's income a month with the sources the owner leaves out (or that stopped) taken out.
func incomeFromSources(d planDoc, b planBaseline) int64 {
	out := int64(0)
	for _, s := range b.IncomeSources {
		if counted, ok := d.IncomeSources[s.Name]; ok && !counted || !ok && s.Stopped {
			out += s.Amount
		}
	}
	return max(0, b.Income-out/12)
}

func resolvePlan(d planDoc, b planBaseline, today time.Time) planInputs {
	jan1 := time.Date(today.Year(), 1, 1, 0, 0, 0, 0, today.Location())
	var loc allocation
	in := planInputs{
		BirthYear: d.BirthYear, StartYear: today.Year(), Elapsed: float64(today.YearDay()-1) / float64(jan1.AddDate(1, 0, 0).Sub(jan1).Hours()/24),
		RetireAge: or(d.RetireAge, planDefault.RetireAge), EndAge: or(d.EndAge, planDefault.EndAge), SSAge: or(d.SSAge, planDefault.SSAge), RetireSpendPct: or(d.RetireSpendPct, planDefault.RetireSpendPct),
		RetireExtra: or(d.RetireExtra, planDefault.RetireExtra), HealthBefore65: or(d.HealthBefore65, planDefault.HealthBefore65),
		Inflation: or(d.Inflation, planDefault.Inflation), ExtraGrowth: planDefault.ExtraGrowth,
		Income: or(d.Income, incomeFromSources(d, b)), Spending: or(d.Spending, b.Spending),
		MortgageMonthly: or(d.MortgageMonthly, 0), MortgageLastYear: or(d.MortgageLast, 0), Events: d.Events,
		Costs: map[string]accountCosts{},
	}
	switch d.SurplusAccount {
	case "":
		in.SurplusAccount = b.SurplusAccount
	case "extra":
	default:
		in.SurplusAccount = d.SurplusAccount
	}
	growth := or(d.Growth, planDefault.Growth)
	for _, ac := range b.Accounts {
		o := d.Accounts[ac.ID]
		if !or(o.Include, ac.Include) {
			continue
		}
		bucket, g := or(o.Bucket, ac.Bucket), ac.Growth
		if ac.Type == "investment" {
			g = growth
			// Only investment accounts swing: cash accounts (a bank savings is a depository, in by default)
			// have no holdings and stay out of the market paths, so they don't weigh in.
			h := b.allocs[ac.ID]
			loc.USStock += h.USStock
			loc.IntlStock += h.IntlStock
			loc.Bonds += h.Bonds
			loc.Cash += h.Cash
			loc.Other += h.Other
			// The part of the balance the holdings don't cover — a brokerage that sends no holdings — counts as
			// stock, like unclassified holdings.
			loc.Unclassified += h.Unclassified + max(max(ac.Balance, 0)-(h.USStock+h.IntlStock+h.Bonds+h.Cash+h.Other+h.Unclassified), 0)
		}
		in.Accounts = append(in.Accounts, projAccount{ID: ac.ID, Bucket: bucket, Balance: max(ac.Balance, 0), Growth: or(o.Growth, g),
			Contribution: or(o.Contribution, ac.Contribution), FromData: ac.Contribution, PenaltyFreeAge: ac.PenaltyFreeAge})
		if bucket == "taxable" {
			in.Costs[ac.ID] = b.costs[ac.ID]
		}
	}
	in.Swing = marketSwing(loc)
	pct := planDefault.StockAfterTax
	in.Stock = planStockIn{Yearly: or(d.StockYearly, b.Stock), Until: cmp.Or(d.StockUntil, "granted"), AfterTaxPct: pct, Granted: int64(math.Round(float64(b.Unvested) * pct / 100))}
	ss := planSS{AtFRA: or(d.SSMonthly, planDefault.SSMonthly), YearsWorked: min(max(in.RetireAge-22, 0), 35), Factor: ssFactor(in.SSAge), Source: "default"} // 22: assumed start of full-time work
	if d.SSMonthly != nil {
		ss.Source = "owner"
	}
	ss.Worked = ssEstimate(ss.AtFRA, ss.YearsWorked)
	ss.Monthly = int64(math.Round(float64(ss.Worked)*ss.Factor/100)) * 100
	in.SS, in.SSMonthly = ss, ss.Monthly
	return in
}

// dataOnly keeps what the data can't know (birth year, events, the mortgage, the owner's Social Security figure
// and whether new stock grants come) and drops every number the owner changed.
func (d planDoc) dataOnly() planDoc {
	return planDoc{BirthYear: d.BirthYear, Events: d.Events, SSMonthly: d.SSMonthly, StockUntil: d.StockUntil, MortgageMonthly: d.MortgageMonthly, MortgageLast: d.MortgageLast}
}

// validate names the first bad field.
func (d planDoc) validate(year int) error {
	bad := func(field, why string) error { return fmt.Errorf("%s %s", field, why) }
	if d.BirthYear < year-110 || d.BirthYear > year-18 {
		return bad("birth_year", fmt.Sprintf("must be between %d and %d", year-110, year-18))
	}
	for f, p := range map[string]*int{"retire_age": d.RetireAge, "end_age": d.EndAge} {
		if p != nil && (*p < 18 || *p > 110) {
			return bad(f, "must be an age from 18 to 110")
		}
	}
	if d.SSAge != nil && (*d.SSAge < 62 || *d.SSAge > 70) {
		return bad("ss_age", "must be from 62 to 70")
	}
	if d.EndAge != nil && *d.EndAge <= year-d.BirthYear {
		return bad("end_age", "must be after your current age")
	}
	for f, p := range map[string]*float64{"inflation": d.Inflation, "growth": d.Growth} {
		if p != nil && (*p < -10 || *p > 20) {
			return bad(f, "must be from -10% to 20%")
		}
	}
	if p := d.RetireSpendPct; p != nil && (*p < 0 || *p > 300) {
		return bad("retire_spend_pct", "must be from 0% to 300%")
	}
	for f, p := range map[string]*int64{"ss_monthly": d.SSMonthly, "retire_extra": d.RetireExtra, "health_before_65": d.HealthBefore65, "income_monthly": d.Income,
		"spending_monthly": d.Spending, "stock_yearly": d.StockYearly, "mortgage_monthly": d.MortgageMonthly} {
		if p != nil && *p < 0 {
			return bad(f, "can't be negative")
		}
	}
	if p := d.MortgageLast; p != nil && (*p < year-1 || *p > year+50) {
		return bad("mortgage_last_year", fmt.Sprintf("must be from %d to %d", year-1, year+50))
	}
	if !slices.Contains([]string{"", "granted", "retire", "none"}, d.StockUntil) {
		return bad("stock_until", "must be granted, retire or none")
	}
	if len(d.IncomeSources) > 100 {
		return bad("income_sources", "can have at most 100 entries")
	}
	for id, o := range d.Accounts {
		f := "accounts." + id
		if o.Bucket != nil && !slices.Contains([]string{"cash", "taxable", "pretax", "roth"}, *o.Bucket) {
			return bad(f+".bucket", "must be cash, taxable, pretax or roth")
		}
		if o.Growth != nil && (*o.Growth < -10 || *o.Growth > 20) {
			return bad(f+".growth", "must be from -10% to 20%")
		}
		if o.Contribution != nil && *o.Contribution < 0 {
			return bad(f+".contribution", "can't be negative")
		}
	}
	if len(d.Events) > 100 {
		return bad("events", "can have at most 100 entries")
	}
	for i, e := range d.Events {
		f := fmt.Sprintf("events[%d]", i)
		switch {
		case !slices.Contains([]string{"expense", "income", "spending", "earning"}, e.Kind):
			return bad(f+".kind", "must be expense, income, spending or earning")
		case strings.TrimSpace(e.Name) == "" || len(e.Name) > 80:
			return bad(f+".name", "must be 1 to 80 characters")
		case e.Year < year || e.Year > d.BirthYear+110:
			return bad(f+".year", "must be this year or later")
		case e.Until != 0 && e.Until < e.Year:
			return bad(f+".until", "must be on or after the year")
		case (e.Kind == "expense" || e.Kind == "income") && e.Amount < 0:
			return bad(f+".amount", "can't be negative")
		}
	}
	return nil
}

// planSS is the monthly Social Security the plan uses and how it got there: the figure at 67 (the owner's from
// ssa.gov, or a default), lowered for fewer working years, then changed for the age it starts.
type planSS struct {
	Monthly     int64   `json:"monthly"`
	AtFRA       int64   `json:"at_fra"`
	Worked      int64   `json:"worked"` // at 67, for YearsWorked
	YearsWorked int     `json:"years_worked"`
	Factor      float64 `json:"factor"`
	Source      string  `json:"source"` // owner or default
}

type planProjection struct {
	Years   []planYear  `json:"years"`
	RunOut  int         `json:"run_out"` // age, 0 = lasts to the end of the plan
	Chance  float64     `json:"chance"`  // share of market paths that last to the end
	Swing   float64     `json:"swing"`   // the yearly market swing the paths use, from the included accounts' holdings
	Low     []int64     `json:"low"`     // assets each year in a poor market: 1 in 10 markets end up below this each year
	Income  int64       `json:"income_from_data"`
	Stock   planStockIn `json:"stock"`
	SS      planSS      `json:"ss"`
	Elapsed float64     `json:"elapsed"`
}

func runPlan(d planDoc, b planBaseline, today time.Time) planProjection {
	in := resolvePlan(d, b, today)
	years, runOut := project(in)
	chance, low := marketRuns(in)
	return planProjection{years, runOut, chance, in.Swing, low, incomeFromSources(d, b), in.Stock, in.SS, in.Elapsed}
}

// savedPlan returns the owner's saved plan document; ok is false when no plan is saved.
func (a *app) savedPlan(ctx context.Context) (planDoc, bool, error) {
	var raw []byte
	err := a.db.QueryRowContext(ctx, `SELECT doc FROM plan WHERE id=1`).Scan(&raw)
	if err == sql.ErrNoRows {
		return planDoc{}, false, nil
	}
	if err != nil {
		return planDoc{}, false, err
	}
	var d planDoc
	if err := json.Unmarshal(raw, &d); err != nil {
		return planDoc{}, false, err
	}
	return d, true, nil
}

func (a *app) planRoutes(mux *http.ServeMux) {
	view := func(w http.ResponseWriter, r *http.Request) {
		today := a.clock()
		b, err := a.planBaseline(r.Context(), today)
		if err != nil {
			apiError(w, err)
			return
		}
		out := map[string]any{"doc": nil, "baseline": b, "defaults": planDefault, "projection": nil, "data_projection": nil}
		if d, ok, err := a.savedPlan(r.Context()); err != nil {
			apiError(w, err)
			return
		} else if ok {
			out["doc"], out["projection"], out["data_projection"] = d, runPlan(d, b, today), runPlan(d.dataOnly(), b, today)
		}
		jsonResponse(w, 200, out)
	}
	read := func(w http.ResponseWriter, r *http.Request) (planDoc, bool) {
		var d planDoc
		if !decode(w, r, &d) {
			return d, false
		}
		if err := d.validate(a.clock().Year()); err != nil {
			jsonResponse(w, 400, map[string]string{"error": err.Error()})
			return d, false
		}
		return d, true
	}
	mux.HandleFunc("GET /api/plan", view)
	mux.HandleFunc("PUT /api/plan", func(w http.ResponseWriter, r *http.Request) {
		d, ok := read(w, r)
		if !ok {
			return
		}
		raw, _ := json.Marshal(d)
		if _, err := a.db.ExecContext(r.Context(), `INSERT INTO plan(id,doc) VALUES(1,$1) ON CONFLICT(id) DO UPDATE SET doc=$1,updated_at=now()`, raw); err != nil {
			apiError(w, err)
			return
		}
		view(w, r)
	})
	// A what-if: the projection for a plan that isn't saved, with the data-only one to compare.
	mux.HandleFunc("POST /api/plan/projection", func(w http.ResponseWriter, r *http.Request) {
		d, ok := read(w, r)
		if !ok {
			return
		}
		today := a.clock()
		b, err := a.planBaseline(r.Context(), today)
		if err != nil {
			apiError(w, err)
			return
		}
		jsonResponse(w, 200, map[string]any{"projection": runPlan(d, b, today), "data_projection": runPlan(d.dataOnly(), b, today)})
	})
}

type goalLink struct {
	AccountID string `json:"account_id"`
	Name      string `json:"name,omitempty"`
	Pct       int    `json:"pct"`
}

type goalInput struct {
	Name         string     `json:"name"`
	Target       *int64     `json:"target"`        // cents, or
	TargetMonths *int       `json:"target_months"` // months of the plan's spending
	TargetDate   string     `json:"target_date"`   // YYYY-MM or ""
	Accounts     []goalLink `json:"accounts"`
}

// goalView is a goal with its progress: Current is the linked balances times their percentages; Needed is the
// saving a month to reach Target by TargetDate; Pace is how much Current grew a month over the last 6 months.
type goalView struct {
	ID int64 `json:"id"`
	goalInput
	Target  int64  `json:"target_amount"`
	Current int64  `json:"current"`
	Reached bool   `json:"reached"`
	Needed  *int64 `json:"needed_monthly,omitempty"`
	Pace    *int64 `json:"pace_monthly,omitempty"`
}

var goalMonth = regexp.MustCompile(`^\d{4}-(0[1-9]|1[0-2])$`)

func (g goalInput) validate() error {
	switch {
	case strings.TrimSpace(g.Name) == "" || len(g.Name) > 80:
		return errors.New("name must be 1 to 80 characters")
	case (g.Target == nil) == (g.TargetMonths == nil):
		return errors.New("set either a target amount or a number of months of expenses")
	case g.Target != nil && *g.Target <= 0:
		return errors.New("target must be more than zero")
	case g.TargetMonths != nil && (*g.TargetMonths < 1 || *g.TargetMonths > 120):
		return errors.New("target_months must be from 1 to 120")
	case g.TargetDate != "" && !goalMonth.MatchString(g.TargetDate):
		return errors.New("target_date must be YYYY-MM")
	}
	for _, l := range g.Accounts {
		if l.Pct < 1 || l.Pct > 100 {
			return errors.New("each account's share must be from 1% to 100%")
		}
	}
	return nil
}

// planSpending is the monthly spending the plan uses: the owner's figure if they set one, else the data's.
func (a *app) planSpending(ctx context.Context, b planBaseline) (int64, error) {
	d, ok, err := a.savedPlan(ctx)
	if err != nil || !ok {
		return b.Spending, err
	}
	return or(d.Spending, b.Spending), nil
}

// snapshotPlan saves the Plan's projection for the current month after a sync: the owner's saved document, the
// resolved inputs the projection ran with, and the yearly path GET /api/plan shows, without the market
// simulation. A month is never overwritten; nothing is stored while the plan can't be projected (no saved plan,
// or no birth year). Failures are the caller's to log; the sync never fails over one.
func (a *app) snapshotPlan(ctx context.Context) error {
	d, ok, err := a.savedPlan(ctx)
	if err != nil || !ok || d.BirthYear == 0 {
		return err
	}
	today := a.clock()
	b, err := a.planBaseline(ctx, today)
	if err != nil {
		return err
	}
	in := resolvePlan(d, b, today)
	years, _ := project(in)
	doc, _ := json.Marshal(d)
	inputs, _ := json.Marshal(in)
	path, _ := json.Marshal(years)
	_, err = a.db.ExecContext(ctx, `INSERT INTO plan_snapshots(month,doc,inputs,years) VALUES($1,$2,$3,$4) ON CONFLICT(month) DO NOTHING`,
		today.Format("2006-01"), doc, inputs, path)
	return err
}

func (a *app) goals(ctx context.Context, today time.Time) ([]goalView, error) {
	b, err := a.planBaseline(ctx, today)
	if err != nil {
		return nil, err
	}
	spending, err := a.planSpending(ctx, b)
	if err != nil {
		return nil, err
	}
	balance := map[string]planAccount{}
	for _, ac := range b.Accounts {
		balance[ac.ID] = ac
	}
	sixAgo := today.AddDate(0, -6, 0).Format(time.DateOnly)
	out := []goalView{}
	rows, err := a.db.QueryContext(ctx, `SELECT g.id,g.name,g.target_cents,g.target_months,g.target_date,
		COALESCE(json_agg(json_build_object('account_id',l.account_id,'pct',l.pct)) FILTER (WHERE l.account_id IS NOT NULL),'[]')
		FROM goals g LEFT JOIN goal_accounts l ON l.goal_id=g.id GROUP BY g.id ORDER BY g.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var g goalView
		var links []byte
		if err := rows.Scan(&g.ID, &g.Name, &g.goalInput.Target, &g.TargetMonths, &g.TargetDate, &links); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(links, &g.Accounts); err != nil {
			return nil, err
		}
		g.Target = or(g.goalInput.Target, spending*int64(or(g.TargetMonths, 0)))
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		g := &out[i]
		var past int64
		for j, l := range g.Accounts {
			ac := balance[l.AccountID]
			g.Accounts[j].Name = ac.Name
			now := max(ac.Balance, 0) * int64(l.Pct) / 100
			g.Current += now
			then := sql.NullInt64{Int64: max(ac.Balance, 0), Valid: true} // no history that far back: no change
			if err := a.db.QueryRowContext(ctx, `SELECT current FROM balances WHERE account_id=$1 AND date<=$2 ORDER BY date DESC LIMIT 1`, l.AccountID, sixAgo).Scan(&then); err != nil && err != sql.ErrNoRows {
				return nil, err
			}
			past += max(then.Int64, 0) * int64(l.Pct) / 100
		}
		g.Reached = g.Current >= g.Target
		pace := (g.Current - past) / 6
		g.Pace = &pace
		if g.TargetDate != "" && !g.Reached {
			due, _ := time.Parse("2006-01", g.TargetDate)
			months := max(1, (due.Year()-today.Year())*12+int(due.Month()-today.Month()))
			need := (g.Target - g.Current + int64(months) - 1) / int64(months)
			g.Needed = &need
		}
	}
	return out, nil
}

func (a *app) goalRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/goals", func(w http.ResponseWriter, r *http.Request) {
		v, err := a.goals(r.Context(), a.clock())
		if err != nil {
			apiError(w, err)
			return
		}
		jsonResponse(w, 200, v)
	})
	// save creates (id 0) or replaces a goal and its links. An account's shares across all goals total at most
	// 100%; the check and the write share one transaction.
	save := func(w http.ResponseWriter, r *http.Request, id int64) {
		var g goalInput
		if !decode(w, r, &g) {
			return
		}
		if err := g.validate(); err != nil {
			jsonResponse(w, 400, map[string]string{"error": err.Error()})
			return
		}
		tx, err := a.db.BeginTx(r.Context(), nil)
		if err != nil {
			apiError(w, err)
			return
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(r.Context(), `LOCK TABLE goal_accounts IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			apiError(w, err)
			return
		}
		for _, l := range g.Accounts {
			var used int
			var name string
			if err := tx.QueryRowContext(r.Context(), `SELECT a.name,COALESCE((SELECT SUM(pct) FROM goal_accounts WHERE account_id=a.id AND goal_id<>$2),0) FROM accounts a WHERE a.id=$1`,
				l.AccountID, id).Scan(&name, &used); err == sql.ErrNoRows {
				jsonResponse(w, 400, map[string]string{"error": "account " + l.AccountID + " not found"})
				return
			} else if err != nil {
				apiError(w, err)
				return
			}
			if used+l.Pct > 100 {
				jsonResponse(w, 400, map[string]string{"error": fmt.Sprintf("%s is already %d%% linked to other goals; %d%% is still free.", name, used, 100-used)})
				return
			}
		}
		if id == 0 {
			err = tx.QueryRowContext(r.Context(), `INSERT INTO goals(name,target_cents,target_months,target_date) VALUES($1,$2,$3,$4) RETURNING id`,
				g.Name, g.Target, g.TargetMonths, g.TargetDate).Scan(&id)
		} else {
			var res sql.Result
			if res, err = tx.ExecContext(r.Context(), `UPDATE goals SET name=$2,target_cents=$3,target_months=$4,target_date=$5 WHERE id=$1`, id, g.Name, g.Target, g.TargetMonths, g.TargetDate); err == nil {
				if n, _ := res.RowsAffected(); n == 0 {
					jsonResponse(w, 404, map[string]string{"error": "goal not found"})
					return
				}
				_, err = tx.ExecContext(r.Context(), `DELETE FROM goal_accounts WHERE goal_id=$1`, id)
			}
		}
		for _, l := range g.Accounts {
			if err == nil {
				_, err = tx.ExecContext(r.Context(), `INSERT INTO goal_accounts(goal_id,account_id,pct) VALUES($1,$2,$3)`, id, l.AccountID, l.Pct)
			}
		}
		if err == nil {
			err = tx.Commit()
		}
		if err != nil {
			apiError(w, err)
			return
		}
		jsonResponse(w, 200, map[string]int64{"id": id})
	}
	mux.HandleFunc("POST /api/goals", func(w http.ResponseWriter, r *http.Request) { save(w, r, 0) })
	mux.HandleFunc("PUT /api/goals/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			jsonResponse(w, 404, map[string]string{"error": "goal not found"})
			return
		}
		save(w, r, id)
	})
	mux.HandleFunc("DELETE /api/goals/{id}", func(w http.ResponseWriter, r *http.Request) {
		if _, err := a.db.ExecContext(r.Context(), `DELETE FROM goals WHERE id::text=$1`, r.PathValue("id")); err != nil {
			apiError(w, err)
			return
		}
		jsonResponse(w, 200, map[string]bool{"deleted": true})
	})
}
