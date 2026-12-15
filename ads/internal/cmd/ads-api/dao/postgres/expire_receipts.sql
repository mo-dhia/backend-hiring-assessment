-- Operator-only maintenance. Allow a full extra day beyond the retry window.
WITH expired AS (
    SELECT owner_id, key_hash
    FROM import_receipts
    WHERE completed_at < statement_timestamp() - interval '192 hours'
      AND result_hash = import_result_v1(owner_id, key_hash, request_hash,
                                        item_count, completed_at, ad_ids)
    ORDER BY completed_at
    LIMIT 500
    FOR UPDATE SKIP LOCKED
)
DELETE FROM import_receipts AS r USING expired AS e
WHERE r.owner_id = e.owner_id AND r.key_hash = e.key_hash;
