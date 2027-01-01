//go:build integration

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	dbmigrations "github.com/Wei-Shaw/sub2api/migrations"
	"github.com/stretchr/testify/require"
)

func TestMigration256Raccoon403RequiresVerification(t *testing.T) {
	ctx := context.Background()
	tx := testEntTx(t)
	repo := newAccountRepositoryWithSQL(tx.Client(), tx, nil)
	migration, err := dbmigrations.FS.ReadFile("256_raccoon_403_revalidation.sql")
	require.NoError(t, err)

	const legacyMessage = "Raccoon upstream denied access (HTTP 403); scheduling disabled."
	const pendingKey = "raccoon_200109_pending"
	reset := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	var id, coolingID int64
	for _, seed := range []struct {
		id    *int64
		reset *time.Time
	}{{&id, nil}, {&coolingID, &reset}} {
		require.NoError(t, scanSingleRow(ctx, tx, `
			INSERT INTO accounts (name, platform, type, credentials, status, schedulable, error_message, rate_limit_reset_at)
			VALUES ('legacy-403', 'raccoon', 'oauth', '{"access_token":"synthetic"}', 'error', FALSE, $1, $2)
			RETURNING id`, []any{legacyMessage, seed.reset}, seed.id))
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO accounts (name, platform, type, status, schedulable, error_message, deleted_at, expires_at)
		VALUES
			('manual-off', 'raccoon', 'oauth', 'active', FALSE, $1, NULL, NULL),
			('other-error', 'raccoon', 'oauth', 'error', FALSE, 'invalid credentials', NULL, NULL),
			('reopened', 'raccoon', 'oauth', 'error', TRUE, $1, NULL, NULL),
			('other-provider', 'openai', 'oauth', 'error', FALSE, $1, NULL, NULL),
			('other-type', 'raccoon', 'apikey', 'error', FALSE, $1, NULL, NULL),
			('deleted', 'raccoon', 'oauth', 'error', FALSE, $1, NOW(), NULL),
			('expired', 'raccoon', 'oauth', 'error', FALSE, $1, NULL, NOW() - INTERVAL '1 day')`, legacyMessage)
	require.NoError(t, err)

	for _, expected := range []int64{2, 0} {
		result, err := tx.ExecContext(ctx, string(migration))
		require.NoError(t, err)
		affected, err := result.RowsAffected()
		require.NoError(t, err)
		require.Equal(t, expected, affected, "only the two exact matches should be restored, once")
	}
	for _, accountID := range []int64{id, coolingID} {
		a, err := repo.GetByID(ctx, accountID)
		require.NoError(t, err)
		require.True(t, a.IsActive())
		require.Empty(t, a.ErrorMessage)
		require.True(t, a.Schedulable)
		require.Equal(t, "synthetic", a.GetCredential("access_token"))
		require.NotEmpty(t, a.GetCredential(pendingKey))
		require.False(t, a.IsSchedulable())
		var count int
		require.NoError(t, scanSingleRow(ctx, tx, `
			SELECT COUNT(*) FROM scheduler_outbox WHERE account_id = $1 AND event_type = $2`,
			[]any{accountID, service.SchedulerOutboxEventAccountChanged}, &count))
		require.Equal(t, 1, count)
		if accountID == coolingID {
			require.NotNil(t, a.RateLimitResetAt)
			require.True(t, reset.Equal(*a.RateLimitResetAt))
			continue
		}

		// Simulate a successful validation of this exact credential generation.
		verified := map[string]any{"access_token": "synthetic"}
		applied, err := repo.UpdateRaccoonOAuthCredentialsIfUnchanged(ctx, id, a.Credentials, a.ProxyID, verified)
		require.NoError(t, err)
		require.True(t, applied)
		ready, err := repo.GetByID(ctx, id)
		require.NoError(t, err)
		require.True(t, ready.IsSchedulable())
	}
}
