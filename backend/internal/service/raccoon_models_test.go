//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRaccoonModelCatalogParse(t *testing.T) {
	body := `{"code":0,"data":{"categories":[{"models":[{"name":" sn-alpha ","display_description":"Alpha","context_window":1000,"params":{"context_window":2000,"max_tokens":200}},{"model_name":"sn-beta","params":{"context_window":3000}},{"name":"hidden","visible":false},{"name":"   "},{"name":"sn-alpha","context_window":999}]}]}}`
	catalog, err := parseRaccoonModelCatalog([]byte(body))
	require.NoError(t, err)
	require.Equal(t, []string{"sn-alpha", "sn-beta"}, catalog.Models)
	require.Equal(t, "upstream", catalog.DiscoverySource)
	require.Equal(t, int64(1000), catalog.Metadata["sn-alpha"].ContextWindow)
	require.Equal(t, int64(200), catalog.Metadata["sn-alpha"].MaxOutputTokens)
	require.Equal(t, int64(3000), catalog.Metadata["sn-beta"].ContextWindow)
	for _, body := range []string{`{"categories":[]}`, `{"data":null,"categories":[]}`, `{"data":{"categories":[{"models":[]}]}}`} {
		catalog, err := parseRaccoonModelCatalog([]byte(body))
		require.NoError(t, err)
		require.NotNil(t, catalog.Models)
		require.Empty(t, catalog.Models)
	}
	for _, body := range []string{`null`, `[]`, `{}`, `{"code":200109,"message":"private-server-details","data":{"categories":[]}}`, `{"data":{"categories":null}}`, `{"data":{"categories":"invalid"}}`, `{"data":[{"id":"default"}]}`, `{"categories":[{"models":[{"name":99}]}]}`, `<html>private</html>`} {
		catalog, err := parseRaccoonModelCatalog([]byte(body))
		require.Error(t, err)
		require.Nil(t, catalog)
		require.NotContains(t, err.Error(), "private")
	}
}

func TestRaccoonModelCatalogRequest(t *testing.T) {
	upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"data":{"categories":[{"models":[{"name":"sn-live"}]}]}}`))}}
	account := raccoonTestAccount()
	account.Credentials["base_url"] = "https://foreign.invalid"
	account.Credentials["office_identity"] = "fixture-org"
	svc := &AccountTestService{httpUpstream: upstream, openaiGatewayService: &OpenAIGatewayService{httpUpstream: upstream}, cfg: upstreamModelSyncTestConfig()}
	catalog, err := svc.SyncUpstreamModelCatalog(context.Background(), account)
	require.NoError(t, err)
	require.Equal(t, []string{"sn-live"}, catalog.Models)
	require.Equal(t, "upstream", catalog.DiscoverySource)
	require.Len(t, upstream.requests, 1)
	require.Equal(t, http.MethodGet, upstream.lastReq.Method)
	require.Equal(t, raccoonModelCatalogURL, upstream.lastReq.URL.String())
	require.Equal(t, "Bearer "+account.GetCredential("access_token"), upstream.lastReq.Header.Get("Authorization"))
	require.Equal(t, "fixture-org", upstream.lastReq.Header.Get("X-Org-Code"))
	require.Empty(t, upstream.lastReq.Header.Get("Cookie"))
	require.Empty(t, upstream.lastReq.Header.Get("X-Api-Key"))
	require.True(t, HTTPUpstreamRedirectsDisabled(upstream.lastReq.Context()))
}

func TestRaccoonModelCatalogFailureNoFallbackOrRetry(t *testing.T) {
	for _, status := range []int{302, 401, 403, 404, 429, 500} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"message":"private-server-details"}`))}}
			account := raccoonTestAccount()
			account.Credentials["model_mapping"] = map[string]any{"fake-fallback": "fake-fallback"}
			svc := &AccountTestService{httpUpstream: upstream, openaiGatewayService: &OpenAIGatewayService{httpUpstream: upstream}, cfg: upstreamModelSyncTestConfig()}
			catalog, err := svc.SyncUpstreamModelCatalog(context.Background(), account)
			require.Error(t, err)
			require.Nil(t, catalog)
			require.Len(t, upstream.requests, 1)
			var syncErr *UpstreamModelSyncError
			require.ErrorAs(t, err, &syncErr)
			require.Equal(t, status, syncErr.StatusCode)
			require.NotContains(t, syncErr.SafeMessage(), "private")
		})
	}
}

func TestRaccoonModelCatalogRejectsInvalidSelectionBeforeNetwork(t *testing.T) {
	for _, mode := range []string{"preview", "apikey", "expired", "proxy", "identity"} {
		t.Run(mode, func(t *testing.T) {
			upstream := &httpUpstreamRecorder{}
			account := raccoonTestAccount()
			switch mode {
			case "preview":
				account.ID = 0
			case "apikey":
				account.Type = AccountTypeAPIKey
			case "expired":
				account.Credentials["access_token"] = raccoonTestToken(true, -1)
			case "proxy":
				id := int64(9)
				account.ProxyID = &id
			case "identity":
				account.Credentials["office_identity"] = "bad\nidentity"
			}
			svc := &AccountTestService{httpUpstream: upstream, openaiGatewayService: &OpenAIGatewayService{httpUpstream: upstream}}
			catalog, err := svc.SyncUpstreamModelCatalog(context.Background(), account)
			require.Error(t, err)
			require.Nil(t, catalog)
			require.Empty(t, upstream.requests)
		})
	}
}

func TestRaccoonModelCatalogRestrictionStopsAndPausesExactAccount(t *testing.T) {
	account := raccoonTestAccount()
	repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: account}}
	upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 429, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":{"code":200109,"message":"private-details"}}`))}}
	svc := &AccountTestService{httpUpstream: upstream, openaiGatewayService: &OpenAIGatewayService{httpUpstream: upstream, accountRepo: repo}}
	catalog, err := svc.SyncUpstreamModelCatalog(context.Background(), account)
	require.Error(t, err)
	require.Nil(t, catalog)
	require.Len(t, upstream.requests, 1)
	require.Equal(t, 1, repo.calls)
	require.True(t, repo.account.Schedulable)
	require.True(t, repo.account.IsRateLimited())
	require.False(t, repo.account.IsSchedulable())
	require.Equal(t, StatusActive, repo.account.Status)
	require.NotContains(t, err.Error(), "private-details")
	// A second manual attempt cannot issue another catalog request while paused.
	_, err = svc.SyncUpstreamModelCatalog(context.Background(), account)
	require.Error(t, err)
	require.Len(t, upstream.requests, 1)
}
