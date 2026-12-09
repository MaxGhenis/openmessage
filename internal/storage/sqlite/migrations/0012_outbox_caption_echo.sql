-- The echo a media send's caption was paired with. The Google adapter sends a
-- caption as a text message of its own, so pairing the caption's echo moves
-- the caption out of the sent message and leaves the echo a row of its own,
-- which no send binds. caption_remote_id claims that echo, so no later frame
-- of the same text (a status re-delivery of the caption, the startup repair)
-- pairs it with another send. Nullable, no default: every existing row gets
-- NULL.
ALTER TABLE outbox
    ADD COLUMN caption_remote_id TEXT
    CHECK (caption_remote_id IS NULL OR trim(caption_remote_id) <> '');

-- Claims by the echo they name, for the echo lookups that skip a claimed
-- caption echo. Not unique: Google reuses remote IDs across threads, so those
-- lookups scope a claim by its sent message's conversation instead.
CREATE INDEX outbox_caption_remote_idx
    ON outbox(account_id, caption_remote_id)
    WHERE caption_remote_id IS NOT NULL;
