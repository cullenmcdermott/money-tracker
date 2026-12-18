-- no_transfer marks a row the owner unpaired (DELETE /api/transactions/{id}/transfer): matchTransfers never
-- pairs it again, so the next sync leaves it alone.
ALTER TABLE transactions ADD COLUMN no_transfer BOOLEAN NOT NULL DEFAULT false;
DROP VIEW cashflow;
CREATE VIEW cashflow AS SELECT t.* FROM transactions t JOIN accounts a ON a.id = t.account_id
  WHERE NOT t.pending AND t.transfer_id IS NULL AND t.effective_category <> 'Transfer' AND a.type IN ('depository', 'credit');
