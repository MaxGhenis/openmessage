-- Carry Signal incoming author-ACI provenance and per-message edit timestamps
-- in v2 so live and migrated Signal replies, chained edits, and replay ordering
-- resolve atomically without relying solely on live inbox frames.
ALTER TABLE messages
    ADD COLUMN signal_author_aci TEXT
    CHECK (
        signal_author_aci IS NULL OR (
            trim(signal_author_aci) <> '' AND
            signal_author_aci = lower(signal_author_aci)
        )
    );

ALTER TABLE messages
    ADD COLUMN signal_last_edit_at_ms INTEGER
    CHECK (signal_last_edit_at_ms IS NULL OR signal_last_edit_at_ms > 0);

CREATE INDEX messages_signal_author_aci_idx
    ON messages(account_id, conversation_id, signal_author_aci, occurred_at_ms, message_id)
    WHERE signal_author_aci IS NOT NULL;

CREATE TABLE signal_message_edits (
    account_id       TEXT NOT NULL,
    conversation_id  TEXT NOT NULL,
    message_id       TEXT NOT NULL,
    edit_at_ms       INTEGER NOT NULL CHECK (edit_at_ms > 0),
    PRIMARY KEY (message_id, edit_at_ms),
    FOREIGN KEY (account_id, conversation_id)
        REFERENCES conversations(account_id, conversation_id) ON DELETE CASCADE,
    FOREIGN KEY (message_id)
        REFERENCES messages(message_id) ON DELETE CASCADE
) STRICT;

CREATE INDEX signal_message_edits_lookup_idx
    ON signal_message_edits(account_id, conversation_id, edit_at_ms, message_id);

CREATE INDEX identities_account_self_idx
    ON identities(account_id, identity_id)
    WHERE is_self = 1;
