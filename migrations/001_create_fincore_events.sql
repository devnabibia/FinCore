CREATE TABLE IF NOT EXISTS fincore_events (
    sequence BIGSERIAL PRIMARY KEY,
    payload JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS fincore_events_created_at_idx
    ON fincore_events (created_at);
