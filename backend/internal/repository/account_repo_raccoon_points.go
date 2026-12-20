package repository

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

var _ service.RaccoonPointsSnapshotRepository = (*accountRepository)(nil)

func (r *accountRepository) GetRaccoonPointsSnapshot(ctx context.Context, id int64, scope [sha256.Size]byte) (*service.RaccoonPointsSnapshot, error) {
	rows, err := r.sql.QueryContext(ctx, `SELECT s.observed_at, s.points
        FROM raccoon_points_snapshots s JOIN accounts a ON a.id = s.account_id
        WHERE s.account_id = $1 AND s.scope_hash = $2 AND a.deleted_at IS NULL AND a.platform = 'raccoon' AND a.type = 'oauth'`, id, scope[:])
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return nil, rows.Err()
	}
	var snapshot service.RaccoonPointsSnapshot
	var raw []byte
	if err := rows.Scan(&snapshot.ObservedAt, &raw); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &snapshot.Points); err != nil {
		return nil, err
	}
	return &snapshot, nil
}

func (r *accountRepository) SaveRaccoonPointsSnapshot(ctx context.Context, id int64, scope [sha256.Size]byte, snapshot *service.RaccoonPointsSnapshot) error {
	raw, err := json.Marshal(&snapshot.Points)
	if err != nil {
		return err
	}
	// Atomic across gateway replicas. Match preferredTo: a newer balance wins even if bills failed.
	_, err = r.sql.ExecContext(ctx, `INSERT INTO raccoon_points_snapshots AS s (account_id, scope_hash, observed_at, points)
        SELECT id, $2, $3, $4::jsonb FROM accounts WHERE id = $1 AND deleted_at IS NULL AND platform = 'raccoon' AND type = 'oauth'
        ON CONFLICT (account_id, scope_hash) DO UPDATE SET observed_at = EXCLUDED.observed_at, points = EXCLUDED.points
        WHERE (EXCLUDED.observed_at, (EXCLUDED.points->>'usage_complete')::boolean)
            > (s.observed_at, (s.points->>'usage_complete')::boolean)`, id, scope[:], snapshot.ObservedAt, string(raw))
	return err
}

var _ service.RaccoonPointsCooldownRepository = (*accountRepository)(nil)

// Only the credential and cooldown seen before dispatch may be updated. In
// particular a slow balance probe cannot clear a later rejection or admin hold.
func (r *accountRepository) UpdateRaccoonPointsCooldownIfUnchanged(ctx context.Context, attempted *service.Account, until *time.Time) (bool, error) {
	credentials, err := json.Marshal(normalizeJSONMap(attempted.Credentials))
	if err != nil {
		return false, err
	}
	result, err := r.sql.ExecContext(ctx, `
    WITH updated AS (
        UPDATE accounts AS a
        SET temp_unschedulable_until = $1::timestamptz,
            temp_unschedulable_reason = CASE WHEN $1::timestamptz IS NOT NULL THEN $2::text END,
            updated_at = NOW()
        WHERE a.id = $3 AND a.deleted_at IS NULL
          AND a.platform = 'raccoon' AND a.type = 'oauth' AND a.status = 'active' AND a.schedulable
          AND a.credentials = $4::jsonb AND a.proxy_id IS NOT DISTINCT FROM $5
          AND a.temp_unschedulable_until IS NOT DISTINCT FROM $6::timestamptz
          AND COALESCE(a.temp_unschedulable_reason, '') = $7
          AND (a.temp_unschedulable_reason = $2 OR
               ($1::timestamptz IS NOT NULL AND (a.temp_unschedulable_until IS NULL OR a.temp_unschedulable_until <= NOW())))
        RETURNING a.id
    )
    INSERT INTO scheduler_outbox (event_type, account_id, group_id, payload)
    SELECT $8, updated.id, NULL, NULL FROM updated`, until, service.RaccoonPointsCooldownReason, attempted.ID,
		string(credentials), attempted.ProxyID, attempted.TempUnschedulableUntil, attempted.TempUnschedulableReason,
		service.SchedulerOutboxEventAccountChanged)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	if err != nil || rows == 0 {
		return false, err
	}
	r.syncSchedulerAccountSnapshotDetached(ctx, attempted.ID)
	return true, nil
}
