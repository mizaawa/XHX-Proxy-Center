-- Display-only last-known points. Never export these with account credentials
-- or touch accounts.updated_at / the scheduler on a periodic refresh.
CREATE TABLE IF NOT EXISTS raccoon_points_snapshots (
    account_id BIGINT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    scope_hash BYTEA NOT NULL CHECK (octet_length(scope_hash) = 32),
    observed_at TIMESTAMPTZ NOT NULL,
    points JSONB NOT NULL CHECK (
        points ? 'available_points' AND jsonb_typeof(points->'available_points') = 'number'
        AND points ? 'usage_complete' AND jsonb_typeof(points->'usage_complete') = 'boolean'
        AND (points->>'usage_complete' = 'false' OR (points ? 'used_points' AND jsonb_typeof(points->'used_points') = 'number'))
    ),
    PRIMARY KEY (account_id, scope_hash)
);
