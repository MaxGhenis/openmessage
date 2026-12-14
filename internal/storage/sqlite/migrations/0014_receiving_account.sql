-- Bind each stored message to the canonical receiving platform account
-- (e.g., WhatsApp JID or Signal account address) so unpairing and re-pairing
-- a different account never sends outbound read receipts for retained messages
-- received under an earlier account.
ALTER TABLE messages
    ADD COLUMN receiving_account TEXT
    CHECK (receiving_account IS NULL OR trim(receiving_account) <> '');
