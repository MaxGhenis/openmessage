-- The chat list returns every favorite, however old. This holds only the
-- favorites, so finding them doesn't read the other conversations.
CREATE INDEX conversations_favorite_idx
    ON conversations(is_favorite)
    WHERE is_favorite = 1;
