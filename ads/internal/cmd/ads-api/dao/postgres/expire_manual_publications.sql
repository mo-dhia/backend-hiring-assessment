-- Operator-only maintenance. Keep an extra day beyond the rolling window.
WITH expired AS (
    SELECT ad_id FROM manual_publications
    WHERE published_at < statement_timestamp() - interval '48 hours'
    ORDER BY published_at, ad_id
    LIMIT 500
    FOR UPDATE SKIP LOCKED
)
DELETE FROM manual_publications AS p USING expired AS e
WHERE p.ad_id = e.ad_id;
