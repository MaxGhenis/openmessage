-- Track failed Google phone echoes against the outbox send (and optional
-- caption) they belong to so live, deferred, and startup echo pairing never
-- bind that send to a subsequent phone-sent message while keeping it eligible
-- once a tagged echo or explicit non-failed status arrives for the row.
ALTER TABLE outbox
    ADD COLUMN failed_echo_remote_id TEXT
    CHECK (failed_echo_remote_id IS NULL OR trim(failed_echo_remote_id) <> '');

ALTER TABLE outbox
    ADD COLUMN failed_caption_remote_id TEXT
    CHECK (failed_caption_remote_id IS NULL OR trim(failed_caption_remote_id) <> '');

CREATE INDEX outbox_failed_echo_remote_idx
    ON outbox(account_id, failed_echo_remote_id)
    WHERE failed_echo_remote_id IS NOT NULL;

CREATE INDEX outbox_failed_caption_remote_idx
    ON outbox(account_id, failed_caption_remote_id)
    WHERE failed_caption_remote_id IS NOT NULL;
