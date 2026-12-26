-- Immutable intended recipient snapshot for legacy-adopted Google outbox rows
-- (kind, remote conversation ID, peer identity IDs, canonical peer keys).
-- Persisting it on the outbox row protects enqueue, dispatch, retry release,
-- send-again, and legacy projection even if both v2 and legacy rosters change
-- before an operation completes. Nullable, no default: existing and non-Google
-- rows remain NULL.
ALTER TABLE outbox
    ADD COLUMN expected_target_json TEXT
    CHECK (expected_target_json IS NULL OR trim(expected_target_json) <> '');
