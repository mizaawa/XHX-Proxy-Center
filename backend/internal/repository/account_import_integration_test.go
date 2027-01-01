//go:build integration

package repository

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestImportDataRaccoonPublishesBoundAccount(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := NewAdminAccountRepository(client, integrationDB, nil)
	svc := service.NewAdminService(
		nil, nil, NewAdminGroupRepository(client, integrationDB), repo, NewProxyRepository(client, integrationDB),
		nil, nil, nil, nil, nil, nil, nil, nil, client, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
	)
	handler := admin.NewAccountHandler(svc, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	name := fmt.Sprintf("raccoon-import-%d", time.Now().UnixNano())
	group, err := client.Group.Create().SetName(name).SetPlatform(service.PlatformRaccoon).Save(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM scheduler_outbox WHERE account_id IN (SELECT id FROM accounts WHERE name = $1)", name)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM account_groups WHERE group_id = $1", group.ID)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM accounts WHERE name = $1", name)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM groups WHERE id = $1", group.ID)
	})

	claims, err := json.Marshal(map[string]any{"iss": "xiaohuanxiong.com/iam", "sub": "fixture-user", "exp": time.Now().Add(time.Hour).Unix()})
	require.NoError(t, err)
	credentials := map[string]any{"access_token": "fixture." + base64.RawURLEncoding.EncodeToString(claims) + ".unsigned", "office_identity": "personal"}
	body, err := json.Marshal(admin.DataImportRequest{
		GroupIDs: []int64{group.ID},
		Data: admin.DataPayload{Proxies: []admin.DataProxy{}, Accounts: []admin.DataAccount{{
			Name: name, Platform: service.PlatformRaccoon, Type: service.AccountTypeOAuth,
			Credentials: credentials, Concurrency: 1,
		}}},
	})
	require.NoError(t, err)
	router := gin.New()
	router.POST("/accounts/data", handler.ImportData)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/accounts/data", bytes.NewReader(body)))
	require.Equal(t, http.StatusOK, rec.Code)
	var result struct{ Data admin.DataImportResult }
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
	require.Empty(t, result.Data.Errors)
	require.Equal(t, 1, result.Data.AccountBound)
	require.Zero(t, result.Data.AccountUnbound)

	accounts, err := repo.ListSchedulableByGroupIDAndPlatform(ctx, group.ID, service.PlatformRaccoon)
	require.NoError(t, err)
	require.Len(t, accounts, 1)
	require.Equal(t, name, accounts[0].Name)
	var events int
	require.NoError(t, integrationDB.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM scheduler_outbox WHERE account_id = $1 AND payload->'group_ids' @> to_jsonb($2::bigint)",
		accounts[0].ID, group.ID).Scan(&events))
	require.Equal(t, 1, events)

	// A surrounding transaction still owns the account, its binding and the outbox.
	tx, err := client.Tx(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	nested, err := svc.CreateAccount(dbent.NewTxContext(ctx, tx), &service.CreateAccountInput{
		Name: name, Platform: service.PlatformRaccoon, Type: service.AccountTypeOAuth, Credentials: credentials,
		GroupIDs: []int64{group.ID}, AtomicGroupBinding: true,
	})
	require.NoError(t, err)
	require.Equal(t, []int64{group.ID}, nested.GroupIDs)
	require.NoError(t, tx.Rollback())
	_, err = repo.GetByID(ctx, nested.ID)
	require.ErrorIs(t, err, service.ErrAccountNotFound)
}
