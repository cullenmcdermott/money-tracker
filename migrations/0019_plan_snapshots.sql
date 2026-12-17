-- The Plan's projection, saved once a month after a successful sync, so a past month's plan can later be
-- compared with what happened. month is YYYY-MM and is never overwritten; doc is the owner's saved plan,
-- inputs the resolved numbers the projection ran with, years the yearly path GET /api/plan shows (without the
-- market simulation).
CREATE TABLE plan_snapshots (
  month TEXT PRIMARY KEY, -- YYYY-MM
  taken_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  doc JSONB NOT NULL,
  inputs JSONB NOT NULL,
  years JSONB NOT NULL
);