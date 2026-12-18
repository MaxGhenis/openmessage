-- Track monotonic send-attempt delivery state on outbox rows so stale
-- failure/accepted echoes cannot overwrite confirmed delivery, and index
-- outbox(account_id, result_remote_id) for untagged failure lookups.
ALTER TABLE outbox
    ADD COLUMN delivery_status TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS outbox_account_result_remote_idx
    ON outbox(account_id, result_remote_id)
    WHERE result_remote_id IS NOT NULL AND result_remote_id <> '';
