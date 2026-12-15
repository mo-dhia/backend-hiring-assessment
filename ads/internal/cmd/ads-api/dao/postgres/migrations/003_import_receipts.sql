-- The reservation and its result are committed with the ads. Keep these IDs
-- even when an ad is deleted so replay cannot recreate it.
CREATE TABLE import_receipts (
    owner_id     UUID NOT NULL,
    key_hash     BYTEA NOT NULL CHECK (octet_length(key_hash) = 32),
    request_hash BYTEA NOT NULL CHECK (octet_length(request_hash) = 32),
    item_count   INTEGER NOT NULL CHECK (item_count BETWEEN 0 AND 500),
    ad_ids       JSONB,
    completed_at TIMESTAMPTZ,
    result_hash  BYTEA,
    PRIMARY KEY (owner_id, key_hash),
    CHECK ((ad_ids IS NULL AND completed_at IS NULL AND result_hash IS NULL)
        OR (ad_ids IS NOT NULL AND completed_at IS NOT NULL AND result_hash IS NOT NULL))
);

CREATE INDEX import_receipts_completed ON import_receipts (completed_at)
    WHERE completed_at IS NOT NULL;

-- Bind the result to this batch using fixed widths and network byte order.
-- A malformed result must be ineligible for both replay and cleanup.
CREATE FUNCTION import_result_v1(owner UUID, key_digest BYTEA, request_digest BYTEA,
                                 n INTEGER, completed TIMESTAMPTZ, ids JSONB)
RETURNS BYTEA LANGUAGE plpgsql IMMUTABLE STRICT AS $$
DECLARE
    packed BYTEA;
    distinct_ids INTEGER;
BEGIN
    IF NOT isfinite(completed) OR jsonb_typeof(ids) <> 'array' THEN
        RETURN NULL;
    END IF;
    IF jsonb_array_length(ids) <> n OR n NOT BETWEEN 0 AND 500
       OR octet_length(key_digest) <> 32 OR octet_length(request_digest) <> 32 THEN
        RETURN NULL;
    END IF;
    SELECT string_agg(int8send(value::bigint), ''::bytea ORDER BY pos),
           count(DISTINCT value)
      INTO packed, distinct_ids
      FROM jsonb_array_elements(ids) WITH ORDINALITY AS a(value, pos)
     WHERE jsonb_typeof(value) = 'number' AND value::text ~ '^[1-9][0-9]*$';
    IF distinct_ids <> n THEN
        RETURN NULL;
    END IF;
    RETURN sha256('import-result-v1'::bytea || uuid_send(owner) || key_digest || request_digest
                  || int4send(n) || timestamptz_send(completed) || coalesce(packed, ''::bytea));
EXCEPTION WHEN numeric_value_out_of_range OR invalid_text_representation THEN
    RETURN NULL;
END;
$$;
