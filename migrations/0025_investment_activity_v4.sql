-- investment_activity, revised so the duplicate-sale filter drops only a true gross duplicate: brokerages can
-- send the same sale twice on one day while it settles -- once gross and once net of a small fee -- followed by
-- a journal out equal to the net amount; the gross row is superseded and dropped here, so only the net one
-- counts. Several same-named payouts on one day, though, are normal activity -- dividends or contributions
-- each paid out and reinvested -- so a positive row is dropped only when the smaller same-named row is within
-- 3% of it and the row itself has no outflow of its own amount.
DROP VIEW investment_activity;
CREATE VIEW investment_activity AS
SELECT t.id, t.account_id, t.date,
  CASE WHEN t.name ~* 'conversion \(incoming\)' THEN abs(t.amount) WHEN t.name ~* 'conversion \(outgoing\)' THEN -abs(t.amount) ELSE t.amount END AS amount,
  t.name, CASE
    WHEN t.transfer_id IS NOT NULL THEN 'contribution'
    WHEN t.name ~* '(contribution|funds received|withdrawal|restricted stock|stock purchase plan deposit|journal (to|frm|from)\M|sharesale|conversion \((incoming|outgoing)\))' THEN 'contribution'
    WHEN t.name ~* '(dividend|interest|bank int\M|capital gain)' THEN 'income'
    WHEN t.amount > 0 AND EXISTS (SELECT 1 FROM transactions o WHERE o.account_id = t.account_id AND o.date = t.date
      AND o.name = t.name AND o.amount = -t.amount AND o.id <> t.id) THEN 'income'
    ELSE 'internal' END AS kind
FROM transactions t JOIN accounts a ON a.id = t.account_id
WHERE NOT t.pending AND a.type IN ('investment', 'other')
  AND NOT (t.amount > 0 AND EXISTS (
    SELECT 1 FROM transactions s JOIN transactions j
      ON j.account_id = s.account_id AND j.date = s.date AND j.amount = -s.amount
    WHERE s.account_id = t.account_id AND s.date = t.date AND s.name = t.name
      AND s.amount > 0 AND s.amount < t.amount
      AND s.amount * 100 >= t.amount * 97
      AND NOT EXISTS (SELECT 1 FROM transactions g WHERE g.account_id = t.account_id AND g.date = t.date
        AND g.amount = -t.amount)));