//go:build unit

package service

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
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
	credentials := loadLiveRaccoonCredentials(t, credentialPath)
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

// Read one explicitly selected credential; do not create another token file or
// log the credential. A multi-account export is deliberately not auto-selected.
func loadLiveRaccoonCredentials(t *testing.T, file string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(file)
	require.NoError(t, err)
	var wrap struct {
		Accounts []struct {
			Platform, Type string
			Credentials    map[string]any
			ProxyKey       string `json:"proxy_key"`
			ProxyID        *int64 `json:"proxy_id"`
		} `json:"accounts"`
	}
	require.NoError(t, json.Unmarshal(raw, &wrap))
	var values map[string]any
	if wrap.Accounts != nil {
		require.Len(t, wrap.Accounts, 1)
		a := wrap.Accounts[0]
		require.Equal(t, PlatformRaccoon, a.Platform)
		require.Equal(t, AccountTypeOAuth, a.Type)
		require.Empty(t, a.ProxyKey)
		require.Nil(t, a.ProxyID)
		values = a.Credentials
	} else {
		require.NoError(t, json.Unmarshal(raw, &values))
	}
	credentials, err := normalizeRaccoonCredentials(values, time.Now())
	require.NoError(t, err)
	return credentials
}

type raccoonLiveChatHTTP struct {
	HTTPUpstream
	client *http.Client
}

func (u *raccoonLiveChatHTTP) Do(r *http.Request, proxy string, _ int64, _ int) (*http.Response, error) {
	if r.Method != http.MethodPost || r.URL.String() != RaccoonChatURL || proxy != "" {
		return nil, os.ErrPermission
	}
	return u.client.Do(r)
}

// Exercise the same streaming service used by the admin connection-test
// handler over a real local HTTP socket, without accepting any console terms.
func TestRaccoonAccountConnectionLive(t *testing.T) {
	file := os.Getenv("RACCOON_CHAT_CREDENTIAL_FILE")
	if file == "" {
		t.Skip("requires explicitly authorized single-account file")
	}
	a := raccoonTestAccount()
	a.Credentials = loadLiveRaccoonCredentials(t, file)
	up := &raccoonLiveChatHTTP{client: &http.Client{Timeout: 45 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}}
	svc := &AccountTestService{httpUpstream: up, openaiGatewayService: &OpenAIGatewayService{httpUpstream: up}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, _ := gin.CreateTestContext(w)
		c.Request = r
		_ = svc.testRaccoonAccountConnection(c, a, RaccoonDefaultModel, "Reply only with one sentence explaining a rainbow in English.")
	}))
	defer server.Close()
	start := time.Now()
	res, err := server.Client().Post(server.URL, "application/json", nil)
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, 200, res.StatusCode)
	scanner := bufio.NewScanner(res.Body)
	var first time.Duration
	completed := false
	for scanner.Scan() {
		data, ok := strings.CutPrefix(scanner.Text(), "data: ")
		if !ok {
			continue
		}
		var event TestEvent
		require.NoError(t, json.Unmarshal([]byte(data), &event))
		require.NotEqual(t, "error", event.Type)
		if first == 0 && event.Type == "content" && event.Text != "" {
			first = time.Since(start)
		}
		if event.Type == "test_complete" {
			completed = event.Success
			break
		}
	}
	require.NoError(t, scanner.Err())
	require.Positive(t, first)
	require.True(t, completed)
	t.Logf("account-connection first_content_ms=%d complete_ms=%d", first.Milliseconds(), time.Since(start).Milliseconds())
}

// Opt-in wall-clock check of the production ticker. No browser or handler polls
// for fresh usage: we only observe snapshots written by the background worker.
func TestRaccoonUsageBackgroundLive(t *testing.T) {
	file := os.Getenv("RACCOON_BACKGROUND_CREDENTIAL_FILE")
	if file == "" {
		t.Skip("requires an explicitly selected account and a five-minute wall-clock run")
	}
	a := raccoonTestAccount()
	a.Credentials = loadLiveRaccoonCredentials(t, file)
	upstream := &raccoonUsageLiveHTTP{client: &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}}
	repo := &raccoonRefreshRepo{rows: []Account{*a}, calls: make(chan struct{}, 4)}
	s := &AccountUsageService{accountRepo: repo, cache: NewUsageCache(), raccoonGateway: &OpenAIGatewayService{httpUpstream: upstream}}
	s.StartRaccoonUsageRefresh()
	defer s.StopRaccoonUsageRefresh()
	snapshotAfter := func(after time.Time, limit time.Duration) *raccoonUsageCacheEntry {
		t.Helper()
		timeout := time.NewTimer(limit)
		defer timeout.Stop()
		poll := time.NewTicker(200 * time.Millisecond)
		defer poll.Stop()
		for {
			select {
			case <-timeout.C:
				t.Fatal("background refresh did not publish a complete points snapshot")
			case <-poll.C:
				if v, ok := s.cache.raccoonCache.Load(a.ID); ok {
					entry := v.(*raccoonUsageCacheEntry)
					if entry.at.After(after) && entry.usage.Error == "" && !entry.usage.RaccoonStale && entry.usage.RaccoonPoints != nil && entry.usage.RaccoonPoints.UsageComplete {
						return entry
					}
				}
			}
		}
	}
	first := snapshotAfter(time.Time{}, 35*time.Second)
	cached, err := s.GetUsageForAccount(t.Context(), a)
	require.NoError(t, err)
	require.Equal(t, first.usage.RaccoonPoints, cached.RaccoonPoints)
	second := snapshotAfter(first.at, 5*time.Minute+40*time.Second)
	s.StopRaccoonUsageRefresh()
	elapsed := second.at.Sub(first.at)
	require.GreaterOrEqual(t, elapsed, 4*time.Minute+25*time.Second)
	require.Less(t, elapsed, 5*time.Minute+40*time.Second)
	require.GreaterOrEqual(t, upstream.calls, 4)
	require.Equal(t, 200, upstream.status)
	before := upstream.calls
	cached, err = s.GetUsageForAccount(t.Context(), a)
	require.NoError(t, err)
	require.Equal(t, second.usage.RaccoonPoints, cached.RaccoonPoints)
	require.Equal(t, before, upstream.calls)
	t.Logf("wall_clock_refresh_ms=%d successful_points_snapshots=2 read_only_http_calls=%d subsequent_read=cache_hit", elapsed.Milliseconds(), before)
}
