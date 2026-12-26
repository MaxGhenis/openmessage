-- Whether a message mentions this account, so that a chat set to mentions only
-- can tell which messages to notify for. Messages stored before this stay 0.
ALTER TABLE messages
    ADD COLUMN mentions_me INTEGER NOT NULL DEFAULT 0
    CHECK (mentions_me IN (0, 1));
