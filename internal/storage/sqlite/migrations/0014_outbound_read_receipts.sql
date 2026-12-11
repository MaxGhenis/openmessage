-- History-sync provenance and monotonic insertion sequence on messages so
-- read-receipt selection never replays backdated sync batches or suffers from
-- SQLite rowid reuse after message deletions.
ALTER TABLE messages
    ADD COLUMN from_history_sync INTEGER NOT NULL DEFAULT 0 CHECK (from_history_sync IN (0, 1));

ALTER TABLE messages
    ADD COLUMN ingest_seq INTEGER NOT NULL DEFAULT 0 CHECK (ingest_seq >= 0);

-- Insertion-order watermark and clamped self-read exclusion set on device read
-- cursors so local-only reads, pause-before-resume, and multiple Signal self-reads
-- clamped behind an unread gap stay excluded monotonically.
ALTER TABLE read_cursors
    ADD COLUMN last_read_rowid INTEGER NOT NULL DEFAULT 0 CHECK (last_read_rowid >= 0);

ALTER TABLE read_cursors
    ADD COLUMN clamped_message_ids_json TEXT NOT NULL DEFAULT '[]';

ALTER TABLE read_cursors
    ADD COLUMN pending_target_ids_json TEXT NOT NULL DEFAULT '[]';

-- Pause generation counter stamped onto read-receipt intents and monotonic
-- delete-time sequence floor so normal inserts avoid extra write/index work.
ALTER TABLE outbox_read_receipts
    ADD COLUMN pause_generation INTEGER NOT NULL DEFAULT 0 CHECK (pause_generation >= 0);

CREATE TABLE read_receipt_state (
    id               INTEGER PRIMARY KEY CHECK (id = 1),
    pause_generation INTEGER NOT NULL DEFAULT 0 CHECK (pause_generation >= 0),
    next_ingest_seq  INTEGER NOT NULL DEFAULT 0 CHECK (next_ingest_seq >= 0),
    updated_at_ms    INTEGER NOT NULL DEFAULT 0 CHECK (updated_at_ms >= 0)
) STRICT;

INSERT INTO read_receipt_state (id, pause_generation, next_ingest_seq, updated_at_ms) VALUES (1, 0, 0, 0);

-- Pre-0014 messages predate outbound read-receipt tracking and must not burst
-- stale receipts after upgrade.
UPDATE messages
   SET from_history_sync = 1;

-- Effective sequence is CASE WHEN ingest_seq > 0 THEN ingest_seq ELSE (rowid << 10) END.
-- Normal inserts leave ingest_seq=0 with zero extra writes; scaling rowids by 1024
-- lets an insert that reuses a deleted rowid bump ingest_seq once without keeping
-- triggers firing on subsequent higher-rowid inserts.
CREATE TRIGGER messages_record_delete_seq AFTER DELETE ON messages
BEGIN
    UPDATE read_receipt_state
       SET next_ingest_seq = MAX(
               next_ingest_seq,
               CASE WHEN OLD.ingest_seq > 0 THEN OLD.ingest_seq ELSE (OLD.rowid << 10) END
           )
     WHERE id = 1;
END;

CREATE TRIGGER messages_assign_ingest_seq AFTER INSERT ON messages
WHEN NEW.ingest_seq = 0
 AND (NEW.rowid << 10) <= COALESCE((SELECT next_ingest_seq FROM read_receipt_state WHERE id = 1), 0)
BEGIN
    UPDATE read_receipt_state
       SET next_ingest_seq = next_ingest_seq + 1
     WHERE id = 1;
    UPDATE messages
       SET ingest_seq = (SELECT next_ingest_seq FROM read_receipt_state WHERE id = 1)
     WHERE rowid = NEW.rowid;
END;
