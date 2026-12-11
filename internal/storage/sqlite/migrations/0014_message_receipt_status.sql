ALTER TABLE messages
ADD COLUMN receipt_status TEXT NOT NULL DEFAULT ''
CHECK (receipt_status IN ('', 'delivered', 'read', 'failed'));

CREATE INDEX IF NOT EXISTS messages_account_remote_outgoing_idx
ON messages(account_id, remote_message_id)
WHERE direction = 'outgoing';

CREATE TABLE pending_peer_receipts (
    account_id             TEXT NOT NULL,
    remote_message_id      TEXT NOT NULL CHECK (trim(remote_message_id) <> ''),
    actor_raw              TEXT NOT NULL CHECK (trim(actor_raw) <> ''),
    remote_conversation_id TEXT NOT NULL DEFAULT '',
    receipt_status         TEXT NOT NULL CHECK (receipt_status IN ('delivered', 'read')),
    created_at_ms          INTEGER NOT NULL CHECK (created_at_ms > 0),
    updated_at_ms          INTEGER NOT NULL CHECK (updated_at_ms >= created_at_ms),
    PRIMARY KEY (account_id, remote_message_id, actor_raw),
    FOREIGN KEY (account_id)
        REFERENCES accounts(account_id) ON DELETE CASCADE
) STRICT;

CREATE INDEX IF NOT EXISTS pending_peer_receipts_created_idx
ON pending_peer_receipts(created_at_ms);
