-- Requeue of legacy PDP IPNI ads looks for context flags byte 0x03
-- (PDP_IPNI_FLAG_PAYLOAD | PDP_IPNI_FLAG_ENCRYPTED). Keep this predicate
-- identical to legacyEncryptedContextByte in tasks/indexing/task_pdp_v0_ipni.go.
CREATE INDEX IF NOT EXISTS ipni_legacy_encrypted_context
    ON ipni (piece_cid, piece_size, order_number DESC)
    WHERE is_rm = FALSE
      AND octet_length(context_id) >= 1
      AND get_byte(context_id, 0) = 3;
