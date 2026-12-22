-- v2-primary counts unread messages from read_cursors, and nothing moved most
-- cursors since the copy from legacy, so every chat would open with a false
-- badge. Start each chat as read: move its account's local device (the one
-- GetLocalInstallationDevice picks) to the time of the chat's newest stored
-- message, or to where counting would start without a cursor if that is later
-- (readPoint in read_cursors.go), so that older history arriving late doesn't
-- count. An empty chat starts there too: the copy from legacy could leave it a
-- cursor at 0. Keep a later cursor. The cursor names no message, since
-- "openmessage repair google-idspace" can't move a message that a cursor names.
-- A new store has no chats yet, so a copy from legacy that follows keeps its own
-- cursors.
INSERT INTO read_cursors (
    account_id, device_id, conversation_id,
    last_read_message_id, last_read_at_ms, updated_at_ms
)
SELECT c.account_id, d.device_id, c.conversation_id, NULL,
       MAX(COALESCE(m.occurred_at_ms, 0), d.created_at_ms, (SELECT created_at_ms FROM store_metadata)),
       CAST(strftime('%s', 'now') AS INTEGER) * 1000
FROM conversations AS c
JOIN devices AS d ON d.device_id = (
    SELECT device_id FROM devices
    WHERE account_id = c.account_id AND kind = 'local_installation'
    ORDER BY is_current DESC, device_id
    LIMIT 1
)
LEFT JOIN messages AS m ON m.message_id = (
    SELECT message_id FROM messages
    WHERE conversation_id = c.conversation_id
    ORDER BY occurred_at_ms DESC, message_id DESC
    LIMIT 1
)
WHERE true
ON CONFLICT(device_id, conversation_id) DO UPDATE SET
    last_read_message_id = excluded.last_read_message_id,
    last_read_at_ms      = excluded.last_read_at_ms,
    updated_at_ms        = excluded.updated_at_ms
WHERE excluded.last_read_at_ms >= read_cursors.last_read_at_ms;
