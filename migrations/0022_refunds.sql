-- A returned purchase arrives as a deposit, so it is money that went out coming back in: it lowers spending in its
-- category instead of counting as income, and a month's income minus spending stays the same either way. A deposit
-- in a spending category is the refund (refund), a deposit with no category or in Income stays income, and Transfer
-- rows never reach this view.
DROP VIEW cashflow;
CREATE VIEW cashflow AS SELECT t.*, (t.amount > 0 AND t.effective_category NOT IN ('', 'Income', 'Transfer')) AS refund
  FROM transactions t JOIN accounts a ON a.id = t.account_id
  WHERE NOT t.pending AND t.transfer_id IS NULL AND t.effective_category <> 'Transfer' AND a.type IN ('depository', 'credit');