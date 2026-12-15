CREATE TABLE IF NOT EXISTS fincore_events (
    sequence BIGSERIAL PRIMARY KEY,
    payload JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS fincore_events_created_at_idx
    ON fincore_events (created_at);

-- The Go service connects with a private database credential. The event log
-- must not be readable or writable through Supabase's public Data API.
ALTER TABLE public.fincore_events ENABLE ROW LEVEL SECURITY;
REVOKE ALL ON TABLE public.fincore_events FROM PUBLIC;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        EXECUTE 'REVOKE ALL ON TABLE public.fincore_events FROM anon';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        EXECUTE 'REVOKE ALL ON TABLE public.fincore_events FROM authenticated';
    END IF;
END
$$;
