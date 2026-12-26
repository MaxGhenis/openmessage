-- The custom tab a person filed a chat under: the ID of a row in the legacy
-- store's tabs table. '' is none, so the chat is in Recent or in Archive.
ALTER TABLE conversations
    ADD COLUMN tab_id TEXT NOT NULL DEFAULT '';
