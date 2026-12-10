-- Record the platform-accepted edit timestamp (e.g., Signal AcceptedAt) so
-- startup projection into the legacy store forwards only verified edit times
-- and passes zero for pre-upgrade edits stamped with local wall time.
ALTER TABLE messages
    ADD COLUMN edit_accepted_at_ms INTEGER
    CHECK (edit_accepted_at_ms IS NULL OR edit_accepted_at_ms > 0);
