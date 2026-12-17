-- Merchants accepted in one batch through POST /api/suggestions/accept-all. A bulk-accepted answer says nothing
-- about whether the source was right, so jev_suggestions rows with this flag stay out of the accuracy table in
-- GET /api/config. The undo clears the flag with the remembered category.
ALTER TABLE jev_suggestions ADD COLUMN bulk_accepted BOOLEAN NOT NULL DEFAULT false;