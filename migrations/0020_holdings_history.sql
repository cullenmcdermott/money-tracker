-- Each day's holdings as the sync last received them (the array of raw holdings, as in holdings.raw). The latest
-- sync of a day wins; accounts that send no holdings get no row. Same date the sync records balances with.
CREATE TABLE holdings_history (
  account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
  date TEXT NOT NULL,
  holdings JSONB NOT NULL,
  PRIMARY KEY (account_id, date)
);