ALTER TABLE outbox ADD COLUMN heuristic_echo INTEGER NOT NULL DEFAULT 0;
ALTER TABLE outbox ADD COLUMN caption_failed INTEGER NOT NULL DEFAULT 0;
ALTER TABLE outbox ADD COLUMN unresolved_caption INTEGER NOT NULL DEFAULT 0;
ALTER TABLE outbox ADD COLUMN displaced_echo_json TEXT;
UPDATE outbox
SET heuristic_echo = 1
WHERE kind IN ('text', 'media')
  AND (
    (result_remote_id IS NOT NULL AND result_remote_id <> '' AND result_remote_id <> transport_request_id)
    OR caption_remote_id IS NOT NULL
  )
  AND account_id IN (SELECT account_id FROM accounts WHERE bridge_key = 'google_messages');
ALTER TABLE messages ADD COLUMN legacy_send_status_at_ms INTEGER NOT NULL DEFAULT 0;
