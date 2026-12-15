-- Keep the publication even if the ad is deleted. Imports never write here.
CREATE TABLE manual_publications (
    ad_id        BIGINT PRIMARY KEY,
    owner_id     UUID NOT NULL,
    published_at TIMESTAMPTZ NOT NULL CHECK (isfinite(published_at))
);
CREATE INDEX manual_publications_owner ON manual_publications (owner_id, published_at DESC);
CREATE INDEX manual_publications_expiry ON manual_publications (published_at, ad_id);

-- Fresh installs start now, with or without sample data. Existing volumes
-- need an explicit cutover policy in ads/upgrade.py before writes resume.
CREATE TABLE manual_quota_start (
    singleton BOOLEAN PRIMARY KEY CHECK (singleton),
    opens_at TIMESTAMPTZ NOT NULL CHECK (isfinite(opens_at))
);

INSERT INTO manual_quota_start (singleton, opens_at)
VALUES (true, statement_timestamp());
