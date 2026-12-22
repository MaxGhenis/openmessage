-- Record how an outbox row's remote ID was reconciled ('exact' when matched
-- by transport_request_id / send response, 'content_fallback' when paired by
-- uncorrelated echo content/time matching) so read surfaces can expose
-- idempotency_key on Google messages only for exact matches. Existing rows
-- remain NULL (unknown) and stay withheld on Google.
ALTER TABLE outbox
    ADD COLUMN reconciliation_source TEXT
    CHECK (reconciliation_source IS NULL OR reconciliation_source IN ('exact', 'content_fallback'));
