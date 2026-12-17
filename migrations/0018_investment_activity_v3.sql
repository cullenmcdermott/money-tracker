-- investment_activity, revised for sales that stay pending: brokerages can send the same sale twice on one
-- day while it settles -- once gross and once net of a small fee -- followed by a journal out equal to the
-- net amount. The gross row is superseded and dropped here, so only the net one counts: a positive row whose
-- name-mate on the same day is smaller and has an opposite outflow to match it was the gross one.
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
      AND s.amount > 0 AND s.amount < t.amount));