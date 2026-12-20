ALTER TABLE outbox ADD COLUMN heuristic_echo INTEGER NOT NULL DEFAULT 0;
ALTER TABLE outbox ADD COLUMN caption_heuristic INTEGER NOT NULL DEFAULT 0;
ALTER TABLE outbox ADD COLUMN caption_failed INTEGER NOT NULL DEFAULT 0;
ALTER TABLE outbox ADD COLUMN unresolved_caption INTEGER NOT NULL DEFAULT 0;
ALTER TABLE outbox ADD COLUMN displaced_echo_json TEXT;
ALTER TABLE outbox ADD COLUMN early_echo_remote_id TEXT;
ALTER TABLE outbox ADD COLUMN early_echo_evidence TEXT;
ALTER TABLE outbox ADD COLUMN early_caption_remote_id TEXT;
ALTER TABLE outbox ADD COLUMN early_caption_evidence TEXT;
ALTER TABLE outbox ADD COLUMN resend_payload_json TEXT;
UPDATE outbox
SET heuristic_echo = 1
WHERE kind IN ('text', 'media')
  AND (
    (result_remote_id IS NOT NULL AND result_remote_id <> '' AND result_remote_id <> transport_request_id)
    OR caption_remote_id IS NOT NULL
  )
  AND account_id IN (SELECT account_id FROM accounts WHERE bridge_key = 'google_messages');
UPDATE outbox
SET caption_heuristic = 1
WHERE kind = 'media'
  AND caption_remote_id IS NOT NULL
  AND account_id IN (SELECT account_id FROM accounts WHERE bridge_key = 'google_messages');
UPDATE outbox
SET unresolved_caption = 1
WHERE kind = 'media'
  AND caption_remote_id IS NULL
  AND caption_failed = 0
  AND account_id IN (SELECT account_id FROM accounts WHERE bridge_key = 'google_messages')
  AND EXISTS (
    SELECT 1
    FROM messages AS m
    WHERE m.message_id = outbox.local_message_id
      AND (trim(COALESCE(m.body, '')) <> '' OR trim(COALESCE(m.reply_to_remote_id, '')) <> '')
  );
UPDATE outbox
SET resend_payload_json = CASE
  WHEN kind = 'media' AND caption_remote_id IS NOT NULL THEN (
    SELECT json_object('body', COALESCE(c.body, ''), 'reply_to_remote_id', c.reply_to_remote_id)
    FROM messages AS c
    WHERE c.account_id = outbox.account_id
      AND c.conversation_id = outbox.conversation_id
      AND c.remote_message_id = outbox.caption_remote_id
    LIMIT 1
  )
  ELSE (
    SELECT json_object('body', COALESCE(m.body, ''), 'reply_to_remote_id', m.reply_to_remote_id)
    FROM messages AS m
    WHERE m.message_id = outbox.local_message_id
  )
END
WHERE kind IN ('text', 'media')
  AND local_message_id IS NOT NULL;
ALTER TABLE messages ADD COLUMN legacy_send_status_at_ms INTEGER NOT NULL DEFAULT 0;
