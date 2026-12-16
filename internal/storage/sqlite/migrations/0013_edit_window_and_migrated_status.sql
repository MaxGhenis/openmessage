-- Carry legacy outgoing send status (e.g. OUTGOING_FAILED / OUTGOING_SENDING)
-- into v2 migrated rows so edit eligibility never treats migrated failed sends
-- as editable, and preserve the first transport confirmation timestamp on outbox
-- rows so late reconcile repairs do not reopen expired platform edit windows.
ALTER TABLE messages
    ADD COLUMN legacy_send_status TEXT
    CHECK (legacy_send_status IS NULL OR trim(legacy_send_status) <> '');

ALTER TABLE outbox
    ADD COLUMN confirmed_at_ms INTEGER
    CHECK (confirmed_at_ms IS NULL OR confirmed_at_ms > 0);
