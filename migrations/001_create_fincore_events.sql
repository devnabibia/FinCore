CREATE SCHEMA IF NOT EXISTS fincore;
REVOKE ALL ON SCHEMA fincore FROM PUBLIC;

CREATE TABLE IF NOT EXISTS fincore.fincore_events (
    sequence BIGSERIAL PRIMARY KEY,
    payload JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS fincore_events_created_at_idx
    ON fincore.fincore_events (created_at);

ALTER TABLE fincore.fincore_events ENABLE ROW LEVEL SECURITY;
REVOKE ALL ON TABLE fincore.fincore_events FROM PUBLIC;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        EXECUTE 'REVOKE ALL ON SCHEMA fincore FROM anon';
        EXECUTE 'REVOKE ALL ON TABLE fincore.fincore_events FROM anon';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        EXECUTE 'REVOKE ALL ON SCHEMA fincore FROM authenticated';
        EXECUTE 'REVOKE ALL ON TABLE fincore.fincore_events FROM authenticated';
    END IF;
END
$$;
