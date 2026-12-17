-- SimpleFIN's balance-date: the day the institution last updated the account's balance ('YYYY-MM-DD'), NULL when
-- it is missing, zero or in the future. The UI flags balances older than a few days as stale; balances rows stay
-- under the sync's date, so net worth history is unchanged.
ALTER TABLE accounts ADD COLUMN balance_date TEXT;