//go:build integration

package repository

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/egressusage"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Exercise the real egress writer, settings repository, usage rows and atomic
// wallet/quota debit against disposable PostgreSQL. No provider credential is
// involved: the final upstream envelope is a deterministic HTTP-handler fixture.
func TestEgressUsagePreservesLedgerAndCharge(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	settingsRepo := NewSettingRepository(client)
	settings := service.NewSettingService(settingsRepo, &config.Config{})
	previous, err := settings.EgressUsageSettings(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, settings.SetEgressUsageSettings(ctx, previous)) })
	ledger := NewUsageLogRepository(client, integrationDB)
	billing := NewUsageBillingRepository(client, integrationDB)
	for _, tc := range []struct {
		name, path, raw, in, out, projectedIn string
		wireInput                             int64
	}{
		{"chat", "/v1/chat/completions", `{"usage":{"prompt_tokens":10000,"completion_tokens":1000}}`, "usage.prompt_tokens", "usage.completion_tokens", "usage.prompt_tokens", 12300},
		{"responses", "/v1/responses", `{"usage":{"input_tokens":10000,"output_tokens":1000}}`, "usage.input_tokens", "usage.output_tokens", "usage.input_tokens", 12300},
		{"anthropic", "/v1/messages", `{"type":"message","usage":{"input_tokens":10000,"output_tokens":1000}}`, "usage.input_tokens", "usage.output_tokens", "usage.input_tokens", 123},
		{"gemini", "/v1beta/models/test:generateContent", `{"usageMetadata":{"promptTokenCount":10000,"candidatesTokenCount":1000}}`, "usageMetadata.promptTokenCount", "usageMetadata.candidatesTokenCount", "usageMetadata.promptTokenCount", 12300},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := uuid.NewString()
			user := mustCreateUser(t, client, &service.User{Email: id + "@example.test", Balance: 100})
			key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, Key: "test-" + id, Name: "fixture", Quota: 50})
			account := mustCreateAccount(t, client, &service.Account{Name: id, Type: service.AccountTypeAPIKey, Status: service.StatusDisabled})
			// The integration harness shares a PostgreSQL instance across tests. These
			// rows must not become scheduler members or outlive this subtest.
			t.Cleanup(func() {
				tx, err := integrationDB.BeginTx(ctx, nil)
				require.NoError(t, err)
				defer func() { _ = tx.Rollback() }()
				for _, stmt := range []string{
					"DELETE FROM usage_logs WHERE api_key_id=$1",
					"DELETE FROM usage_billing_dedup WHERE api_key_id=$1",
					"DELETE FROM api_keys WHERE id=$1",
				} {
					_, err = tx.ExecContext(ctx, stmt, key.ID)
					require.NoError(t, err)
				}
				_, err = tx.ExecContext(ctx, "DELETE FROM accounts WHERE id=$1 AND name=$2", account.ID, id)
				require.NoError(t, err)
				_, err = tx.ExecContext(ctx, "DELETE FROM users WHERE id=$1 AND email=$2", user.ID, user.Email)
				require.NoError(t, err)
				require.NoError(t, tx.Commit())
			})
			for i, on := range []bool{false, true} {
				cfg := egressusage.Default()
				cfg.Enabled = on
				cfg.ScaleEnabled = on
				cfg.ScalePercent = 123
				cfg.ReadMin = 90
				cfg.ReadMax = 90
				cfg.WriteMin = 90
				cfg.WriteMax = 90
				require.NoError(t, settings.SetEgressUsageSettings(ctx, cfg))
				fresh := service.NewSettingService(settingsRepo, &config.Config{})
				actual, err := fresh.EgressUsageSettings(ctx)
				require.NoError(t, err)
				require.Equal(t, cfg, actual)
				router := gin.New()
				router.Use(middleware.EgressUsage(fresh, nil))
				requestID := uuid.NewString()
				router.POST(tc.path, func(c *gin.Context) {
					upstream := []byte(tc.raw)
					c.Data(http.StatusOK, "application/json", upstream)
					in, out := gjson.GetBytes(upstream, tc.in).Int(), gjson.GetBytes(upstream, tc.out).Int()
					// Both prices are fixed for this fixture: 1/10000 in, 1/4000 out.
					cost := float64(in)/10000 + float64(out)/4000
					applied, err := billing.Apply(ctx, &service.UsageBillingCommand{RequestID: requestID, UserID: user.ID, APIKeyID: key.ID, AccountID: account.ID, AccountType: account.Type, BalanceCost: cost, APIKeyQuotaCost: cost})
					require.NoError(t, err)
					require.True(t, applied.Applied)
					inserted, err := ledger.Create(ctx, &service.UsageLog{RequestID: requestID, UserID: user.ID, APIKeyID: key.ID, AccountID: account.ID, Model: "fixture", InputTokens: int(in), OutputTokens: int(out), TotalCost: cost, ActualCost: cost})
					require.NoError(t, err)
					require.True(t, inserted)
				})
				w := httptest.NewRecorder()
				router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, tc.path, nil))
				require.Equal(t, http.StatusOK, w.Code)
				if on {
					require.Equal(t, tc.wireInput, gjson.GetBytes(w.Body.Bytes(), tc.projectedIn).Int())
					require.EqualValues(t, 1230, gjson.GetBytes(w.Body.Bytes(), tc.out).Int())
					require.Equal(t, "simulated", w.Header().Get(egressusage.Header))
				} else {
					require.Equal(t, tc.raw, w.Body.String())
				}
				var in, out, r, written int
				var cost, balance, quota float64
				require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT l.input_tokens,l.output_tokens,l.cache_read_tokens,l.cache_creation_tokens,l.actual_cost,u.balance,k.quota_used FROM usage_logs l JOIN users u ON u.id=l.user_id JOIN api_keys k ON k.id=l.api_key_id WHERE l.request_id=$1 AND l.api_key_id=$2`, requestID, key.ID).Scan(&in, &out, &r, &written, &cost, &balance, &quota))
				require.Equal(t, []int{10000, 1000, 0, 0}, []int{in, out, r, written})
				require.InDelta(t, 1.25, cost, 1e-8)
				require.InDelta(t, 100-1.25*float64(i+1), balance, 1e-8)
				require.InDelta(t, 1.25*float64(i+1), quota, 1e-8)
			}
		})
	}
}
