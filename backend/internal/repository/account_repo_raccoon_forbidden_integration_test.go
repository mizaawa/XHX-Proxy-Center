//go:build integration

package repository

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestRaccoonForbiddenStorage(t *testing.T) {
	ctx := context.Background()
	tx := testEntTx(t)
	repo := newAccountRepositoryWithSQL(tx.Client(), tx, nil)

	seed := mustCreateAccount(t, tx.Client(), &service.Account{
		Name: "raccoon-forbidden", Platform: service.PlatformRaccoon, Type: service.AccountTypeOAuth,
		Status: service.StatusActive, Schedulable: true, Credentials: map[string]any{"access_token": "synthetic"},
	})
	original, err := repo.GetByID(ctx, seed.ID)
	require.NoError(t, err)
	stale := map[string]any{"access_token": "other"}
	applied, err := repo.SetRaccoonOAuthForbiddenIfUnchanged(ctx, seed.ID, stale, original.ProxyID, service.RaccoonForbiddenMessage)
	require.NoError(t, err)
	require.False(t, applied)
	applied, err = repo.SetRaccoonOAuthForbiddenIfUnchanged(ctx, seed.ID, original.Credentials, original.ProxyID, service.RaccoonForbiddenMessage)
	require.NoError(t, err)
	require.True(t, applied)
	disabled, err := repo.GetByID(ctx, seed.ID)
	require.NoError(t, err)
	require.Equal(t, service.StatusError, disabled.Status)
	require.False(t, disabled.Schedulable)
	require.Equal(t, service.RaccoonForbiddenMessage, disabled.ErrorMessage)
	applied, err = repo.SetRaccoonOAuthForbiddenIfUnchanged(ctx, seed.ID, original.Credentials, original.ProxyID, service.RaccoonForbiddenMessage)
	require.NoError(t, err)
	require.False(t, applied)

	// An error account whose scheduling toggle was turned back on must also close.
	reopened := mustCreateAccount(t, tx.Client(), &service.Account{
		Name: "raccoon-forbidden-reopened", Platform: service.PlatformRaccoon, Type: service.AccountTypeOAuth,
		Status: service.StatusError, ErrorMessage: "previous error", Schedulable: true, Credentials: map[string]any{"access_token": "synthetic-two"},
	})
	read, err := repo.GetByID(ctx, reopened.ID)
	require.NoError(t, err)
	applied, err = repo.SetRaccoonOAuthForbiddenIfUnchanged(ctx, reopened.ID, read.Credentials, read.ProxyID, service.RaccoonForbiddenMessage)
	require.NoError(t, err)
	require.True(t, applied)
	closed, err := repo.GetByID(ctx, reopened.ID)
	require.NoError(t, err)
	require.Equal(t, service.StatusError, closed.Status)
	require.False(t, closed.Schedulable)
	require.Equal(t, service.RaccoonForbiddenMessage, closed.ErrorMessage)

	// A 403 from an old login must not disable a newer rotated login.
	rotating := mustCreateAccount(t, tx.Client(), &service.Account{
		Name: "raccoon-forbidden-rotating", Platform: service.PlatformRaccoon, Type: service.AccountTypeOAuth,
		Status: service.StatusActive, Schedulable: true, Credentials: map[string]any{"access_token": "before-rotation"},
	})
	before, err := repo.GetByID(ctx, rotating.ID)
	require.NoError(t, err)
	rotated := map[string]any{"access_token": "after-rotation", "_token_version": int64(2)}
	applied, err = repo.UpdateRaccoonOAuthCredentialsIfUnchanged(ctx, rotating.ID, before.Credentials, before.ProxyID, rotated)
	require.NoError(t, err)
	require.True(t, applied)
	applied, err = repo.SetRaccoonOAuthForbiddenIfUnchanged(ctx, rotating.ID, before.Credentials, before.ProxyID, service.RaccoonForbiddenMessage)
	require.NoError(t, err)
	require.False(t, applied)
	current, err := repo.GetByID(ctx, rotating.ID)
	require.NoError(t, err)
	require.Equal(t, service.StatusActive, current.Status)
	require.True(t, current.Schedulable)
	require.Equal(t, "after-rotation", current.GetCredential("access_token"))
}
