-- Raccoon daily check-in task state, batch runs and per-account run items.
-- Historical run items intentionally keep the account name without an accounts FK.
CREATE TABLE IF NOT EXISTS raccoon_checkin_states (
    account_id BIGINT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    checkin_date DATE NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('success', 'failed')),
    receipt_id TEXT NOT NULL DEFAULT '',
    message TEXT NOT NULL DEFAULT '',
    checked_at TIMESTAMPTZ,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (account_id, checkin_date)
);

CREATE TABLE IF NOT EXISTS raccoon_task_runs (
    id BIGSERIAL PRIMARY KEY,
    trigger TEXT NOT NULL CHECK (trigger IN ('manual', 'scheduled')),
    checkin_date DATE NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('running', 'completed', 'failed')),
    total INTEGER NOT NULL DEFAULT 0,
    succeeded INTEGER NOT NULL DEFAULT 0,
    skipped INTEGER NOT NULL DEFAULT 0,
    failed INTEGER NOT NULL DEFAULT 0,
    error_message TEXT NOT NULL DEFAULT '',
    started_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    finished_at TIMESTAMPTZ
);

-- At most one scheduled run per Beijing date, shared across gateway instances.
CREATE UNIQUE INDEX IF NOT EXISTS idx_raccoon_task_runs_scheduled_day
    ON raccoon_task_runs (checkin_date) WHERE trigger = 'scheduled';
CREATE INDEX IF NOT EXISTS idx_raccoon_task_runs_started
    ON raccoon_task_runs (started_at DESC);

CREATE TABLE IF NOT EXISTS raccoon_task_run_items (
    id BIGSERIAL PRIMARY KEY,
    run_id BIGINT NOT NULL REFERENCES raccoon_task_runs(id) ON DELETE CASCADE,
    account_id BIGINT NOT NULL,
    account_name TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL CHECK (status IN ('pending', 'running', 'success', 'skipped', 'failed')),
    message TEXT NOT NULL DEFAULT '',
    receipt_id TEXT NOT NULL DEFAULT '',
    started_at TIMESTAMPTZ,
    finished_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_raccoon_task_run_items_run
    ON raccoon_task_run_items (run_id);
