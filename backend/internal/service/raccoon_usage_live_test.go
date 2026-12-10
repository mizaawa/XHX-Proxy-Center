//go:build unit

package service

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Only an explicitly supplied local credential file enables this read-only test.
// The HTTP adapter makes real requests; production token, origin, identity,
// response parsing and cache logic are exercised without needing a database.
type raccoonUsageLiveHTTP struct {
	HTTPUpstream
	calls  int
	status int
	client *http.Client
}

func (u *raccoonUsageLiveHTTP) Do(req *http.Request, proxy string, _ int64, _ int) (*http.Response, error) {
	if req.Method != http.MethodGet || (req.URL.Scheme != "https" || req.URL.Host != "xiaohuanxiong.com" || (req.URL.Path != "/api/web/points/v1/balance" && req.URL.Path != "/api/web/points/v2/bills")) || proxy != "" {
		return nil, os.ErrPermission
	}
	u.calls++
	response, err := u.client.Do(req)
	if response != nil {
		u.status = response.StatusCode
	}
	return response, err
}
func TestRaccoonUsageLiveReadOnly(t *testing.T) {
	credentialPath := os.Getenv("RACCOON_USAGE_CREDENTIAL_FILE")
	if credentialPath == "" {
		t.Skip("requires explicit authorized credential file")
	}
	raw, err := os.ReadFile(credentialPath)
	require.NoError(t, err)
	credentials, err := normalizeRaccoonCredentials(func() map[string]any {
		var values map[string]any
		e := json.Unmarshal(raw, &values)
		require.NoError(t, e)
		return values
	}(), time.Now())
	require.NoError(t, err)
	a := raccoonTestAccount()
	a.Credentials = credentials
	upstream := &raccoonUsageLiveHTTP{client: &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}}
	s := &AccountUsageService{cache: NewUsageCache(), raccoonGateway: &OpenAIGatewayService{httpUpstream: upstream}}
	info, err := s.GetUsageForAccount(context.Background(), a, true)
	require.NoError(t, err)
	require.Empty(t, info.Error)
	require.NotNil(t, info.RaccoonPoints)
	require.Equal(t, 200, upstream.status)
	require.GreaterOrEqual(t, upstream.calls, 2)
	require.True(t, info.RaccoonPoints.UsageComplete)
	requestsBeforeCache := upstream.calls
	again, err := s.GetUsageForAccount(context.Background(), a)
	require.NoError(t, err)
	require.Equal(t, info, again)
	require.Equal(t, requestsBeforeCache, upstream.calls)
	safe, err := json.MarshalIndent(info, "", "  ")
	require.NoError(t, err)
	if resultPath := os.Getenv("RACCOON_USAGE_RESULT_FILE"); resultPath != "" {
		require.NoError(t, os.WriteFile(resultPath, safe, 0600))
	}
	t.Logf("used_points=%d usage_complete=%t", *info.RaccoonPoints.UsedPoints, info.RaccoonPoints.UsageComplete)
	t.Logf("read-only balance+bills HTTP=%d requests=%d cache=hit available_points=%d", upstream.status, upstream.calls, info.RaccoonPoints.AvailablePoints)
}
