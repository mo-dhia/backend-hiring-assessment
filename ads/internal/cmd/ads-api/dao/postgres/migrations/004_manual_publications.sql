-- Keep the publication even if the ad is deleted. Imports never write here.
CREATE TABLE manual_publications (
    ad_id        BIGINT PRIMARY KEY,
    owner_id     UUID NOT NULL,
    published_at TIMESTAMPTZ NOT NULL CHECK (isfinite(published_at))
);
CREATE INDEX manual_publications_owner ON manual_publications (owner_id, published_at DESC);
CREATE INDEX manual_publications_expiry ON manual_publications (published_at, ad_id);

-- Older ads don't identify their source. Allow a full day for old writes to
-- expire, except at stock initialization. A deletion can't rewind the sequence.
-- Use ads/upgrade.py for existing volumes. It always imposes the full pause.
CREATE TABLE manual_quota_start (
    singleton BOOLEAN PRIMARY KEY CHECK (singleton),
    opens_at TIMESTAMPTZ NOT NULL CHECK (isfinite(opens_at))
);

INSERT INTO manual_quota_start (singleton, opens_at)
SELECT true, clock_timestamp() + CASE
    WHEN (SELECT is_called AND last_value = 100 FROM ads_id_seq)
        AND NOT EXISTS (SELECT FROM import_receipts)
        AND NOT EXISTS (SELECT FROM ads WHERE id < 1)
        AND NOT EXISTS (SELECT FROM ads WHERE id > 100)
        AND (SELECT count(*) FROM ads WHERE id BETWEEN 1 AND 100
             AND created_at >= TIMESTAMPTZ '2024-01-01 00:00:00+00'
             AND created_at < TIMESTAMPTZ '2025-01-01 00:00:00+00') = 100
    THEN interval '0' ELSE interval '24 hours' END;
