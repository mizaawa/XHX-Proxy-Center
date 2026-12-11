package repository

import (
	"context"
	"crypto/sha256"
	"encoding/json"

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
	// Atomic across gateway replicas. The bool/timestamp ordering mirrors preferredTo.
	_, err = r.sql.ExecContext(ctx, `INSERT INTO raccoon_points_snapshots AS s (account_id, scope_hash, observed_at, points)
        SELECT id, $2, $3, $4::jsonb FROM accounts WHERE id = $1 AND deleted_at IS NULL AND platform = 'raccoon' AND type = 'oauth'
        ON CONFLICT (account_id, scope_hash) DO UPDATE SET observed_at = EXCLUDED.observed_at, points = EXCLUDED.points
        WHERE ((EXCLUDED.points->>'usage_complete')::boolean, EXCLUDED.observed_at)
            > ((s.points->>'usage_complete')::boolean, s.observed_at)`, id, scope[:], snapshot.ObservedAt, string(raw))
	return err
}
