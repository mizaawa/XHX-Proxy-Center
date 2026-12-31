package repository

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

var _ service.RaccoonForbiddenRepository = (*accountRepository)(nil)

// SetRaccoonOAuthForbiddenIfUnchanged turns the scheduling toggle off only for
// the exact credential and proxy generation that received HTTP 403. An active
// account with its toggle already on, or an error account whose toggle was
// turned back on, is closed atomically with scheduler invalidation.
func (r *accountRepository) SetRaccoonOAuthForbiddenIfUnchanged(
	ctx context.Context,
	id int64,
	expectedCredentials map[string]any,
	expectedProxyID *int64,
	errorMessage string,
) (bool, error) {
	if r == nil || r.sql == nil {
		return false, errors.New("account repository SQL executor is not configured")
	}
	expectedJSON, err := json.Marshal(normalizeJSONMap(expectedCredentials))
	if err != nil {
		return false, err
	}
	result, err := r.sql.ExecContext(ctx, `
		WITH updated AS (
		UPDATE accounts AS a
		SET status = $1,
			error_message = $2,
			schedulable = FALSE,
			updated_at = NOW()
		WHERE a.id = $3
			AND a.deleted_at IS NULL
			AND a.platform = $4
			AND a.type = $5
			AND a.status IN ($6, $7)
			AND a.schedulable
			AND (a.credentials - 'raccoon_200109_pending') = ($8::jsonb - 'raccoon_200109_pending')
			AND a.proxy_id IS NOT DISTINCT FROM $9
		RETURNING a.id
		)
		INSERT INTO scheduler_outbox (event_type, account_id, group_id, payload)
		SELECT $10, updated.id, NULL, NULL FROM updated
	`,
		service.StatusError,
		errorMessage,
		id,
		service.PlatformRaccoon,
		service.AccountTypeOAuth,
		service.StatusActive,
		service.StatusError,
		string(expectedJSON),
		expectedProxyID,
		service.SchedulerOutboxEventAccountChanged,
	)
	if err != nil {
		return false, err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if rowsAffected == 0 {
		return false, nil
	}
	r.syncSchedulerAccountSnapshotDetached(ctx, id)
	return true, nil
}
