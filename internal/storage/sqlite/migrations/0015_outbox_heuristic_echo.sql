ALTER TABLE outbox ADD COLUMN heuristic_echo INTEGER NOT NULL DEFAULT 0;
UPDATE outbox
SET heuristic_echo = 1
WHERE kind = 'media'
  AND result_remote_id IS NOT NULL
  AND result_remote_id <> ''
  AND result_remote_id <> transport_request_id
  AND account_id IN (SELECT account_id FROM accounts WHERE bridge_key = 'google_messages');
ALTER TABLE messages ADD COLUMN legacy_send_status_at_ms INTEGER NOT NULL DEFAULT 0;
