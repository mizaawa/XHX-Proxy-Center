//go:build unit

package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

type raccoonSnapshotTestStore struct {
	AccountRepository
	id      int64
	scope   [sha256.Size]byte
	saved   *RaccoonPointsSnapshot
	offline bool
	writes  int
}

func (r *raccoonSnapshotTestStore) GetRaccoonPointsSnapshot(_ context.Context, id int64, scope [sha256.Size]byte) (*RaccoonPointsSnapshot, error) {
	if r.offline {
		return nil, errors.New("offline")
	}
	if r.id == id && r.scope == scope {
		return r.saved, nil
	}
	return nil, nil
}
func (r *raccoonSnapshotTestStore) SaveRaccoonPointsSnapshot(_ context.Context, id int64, scope [sha256.Size]byte, s *RaccoonPointsSnapshot) error {
	if r.offline {
		return errors.New("offline")
	}
	r.id, r.scope, r.saved = id, scope, s
	r.writes++
	return nil
}
func (r *raccoonSnapshotTestStore) restart(responses ...*http.Response) (*AccountUsageService, *httpUpstreamRecorder) {
	upstream := &httpUpstreamRecorder{responses: responses}
	return &AccountUsageService{accountRepo: r, cache: NewUsageCache(), raccoonGateway: &OpenAIGatewayService{httpUpstream: upstream}}, upstream
}
func snapshotProbe(t *testing.T, s *AccountUsageService, a *Account, force bool) *UsageInfo {
	t.Helper()
	result, err := s.GetUsageForAccount(context.Background(), a, force)
	require.NoError(t, err)
	return result
}
func TestRaccoonPointsSnapshotSurvivesRestartAndIncompleteUpstream(t *testing.T) {
	a := raccoonTestAccount()
	store := &raccoonSnapshotTestStore{}
	initial, _ := store.restart(raccoonBalanceResponse(200, raccoonBalanceFixture), raccoonBalanceResponse(200, raccoonBillsFixture))
	first := snapshotProbe(t, initial, a, true)
	require.False(t, first.RaccoonPointsCached)
	require.Equal(t, 1, store.writes)
	checkCache := func(t *testing.T, v *UsageInfo) {
		t.Helper()
		require.True(t, v.RaccoonPointsCached)
		require.True(t, v.RaccoonStale)
		require.Equal(t, first.RaccoonPoints, v.RaccoonPoints)
		require.Equal(t, first.UpdatedAt, v.UpdatedAt)
		require.Equal(t, 1, store.writes)
	}
	a.Credentials["model_mapping"] = map[string]any{"model": "model"}
	cold, u := store.restart()
	checkCache(t, snapshotProbe(t, cold, a, false))
	require.Empty(t, u.requests, "an ordinary cold read must not await the upstream")
	for _, tc := range []struct {
		name      string
		responses []*http.Response
		code      string
	}{
		{"rate limited", []*http.Response{raccoonBalanceResponse(429, "private")}, "rate_limited"},
		{"missing balance", []*http.Response{raccoonBalanceResponse(200, `{"code":0,"data":{}}`)}, "invalid_response"},
		{"login expired", []*http.Response{raccoonBalanceResponse(401, "private")}, "unauthenticated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, up := store.restart(tc.responses...)
			v := snapshotProbe(t, service, a, true)
			checkCache(t, v)
			require.Equal(t, tc.code, v.ErrorCode)
			checkCache(t, snapshotProbe(t, service, a, true))
			require.Len(t, up.requests, len(tc.responses))
		})
	}
	a.Schedulable = false
	paused, u := store.restart()
	v := snapshotProbe(t, paused, a, false)
	checkCache(t, v)
	require.Equal(t, "account_unavailable", v.ErrorCode)
	require.Empty(t, u.requests)
	a.Schedulable = true
	recovery, _ := store.restart(raccoonBalanceResponse(200, `{"code":0,"data":{"available_points":0}}`), raccoonBalanceResponse(200, `{"code":0,"data":{"items":[],"has_more":false}}`))
	v = snapshotProbe(t, recovery, a, true)
	require.False(t, v.RaccoonPointsCached)
	require.False(t, v.RaccoonStale)
	require.Zero(t, v.RaccoonPoints.AvailablePoints)
	require.NotNil(t, v.RaccoonPoints.UsedPoints)
	require.Zero(t, *v.RaccoonPoints.UsedPoints)
	require.Equal(t, 2, store.writes)
	cold, _ = store.restart()
	cached := snapshotProbe(t, cold, a, false)
	require.Equal(t, v.RaccoonPoints, cached.RaccoonPoints)
	require.Equal(t, v.UpdatedAt, cached.UpdatedAt)
}

func TestRaccoonPointsSnapshotBalanceOnlyAndIdentityIsolation(t *testing.T) {
	a := raccoonTestAccount()
	store := &raccoonSnapshotTestStore{}
	s, _ := store.restart(raccoonBalanceResponse(200, raccoonBalanceFixture), raccoonBalanceResponse(500, "offline"))
	first := snapshotProbe(t, s, a, true)
	require.Nil(t, first.RaccoonPoints.UsedPoints)
	require.Equal(t, 1, store.writes)
	cold, _ := store.restart(raccoonBalanceResponse(503, "offline"))
	cached := snapshotProbe(t, cold, a, true)
	require.True(t, cached.RaccoonPointsCached)
	require.Equal(t, first.RaccoonPoints, cached.RaccoonPoints)
	require.Nil(t, cached.RaccoonPoints.UsedPoints)
	for name, change := range map[string]func(*Account){
		"account":      func(b *Account) { b.ID++ },
		"organization": func(b *Account) { b.Credentials["office_identity"] = "elsewhere" },
		"bearer":       func(b *Account) { b.Credentials["access_token"] = raccoonTestToken(true, 7200) },
		"proxy":        func(b *Account) { id := int64(12); b.ProxyID = &id },
	} {
		t.Run(name, func(t *testing.T) {
			b := *a
			b.Credentials = shallowCopyMap(a.Credentials)
			change(&b)
			b.Schedulable = false
			s, u := store.restart()
			v := snapshotProbe(t, s, &b, false)
			require.Nil(t, v.RaccoonPoints)
			require.False(t, v.RaccoonPointsCached)
			require.Empty(t, u.requests)
		})
	}
}

func TestRaccoonPointsSnapshotStoreFailureKeepsMemoryFallback(t *testing.T) {
	store := &raccoonSnapshotTestStore{offline: true}
	a := raccoonTestAccount()
	service, _ := store.restart(raccoonBalanceResponse(200, raccoonBalanceFixture), raccoonBalanceResponse(200, raccoonBillsFixture), raccoonBalanceResponse(503, "upstream offline"))
	first := snapshotProbe(t, service, a, false)
	require.False(t, first.RaccoonPointsCached)
	v := snapshotProbe(t, service, a, true)
	require.Equal(t, first.RaccoonPoints, v.RaccoonPoints)
	require.True(t, v.RaccoonPointsCached)
	require.Equal(t, first.UpdatedAt, v.UpdatedAt)
}

func TestRaccoonFreshZeroOverridesOldCompletePoints(t *testing.T) {
	a := raccoonTestAccount()
	store := &raccoonSnapshotTestStore{}
	s, _ := store.restart(raccoonBalanceResponse(200, raccoonBalanceFixture), raccoonBalanceResponse(200, raccoonBillsFixture), raccoonBalanceResponse(200, `{"code":0,"data":{"available_points":0}}`), raccoonBalanceResponse(503, "unavailable"))
	first := snapshotProbe(t, s, a, true)
	require.True(t, first.RaccoonPoints.UsageComplete)
	live := snapshotProbe(t, s, a, true)
	require.Zero(t, live.RaccoonPoints.AvailablePoints)
	require.Nil(t, live.RaccoonPoints.UsedPoints)
	require.False(t, live.RaccoonPointsCached)
	cold, _ := store.restart()
	v := snapshotProbe(t, cold, a, false)
	require.True(t, v.RaccoonPointsCached)
	require.Zero(t, v.RaccoonPoints.AvailablePoints)
	require.Nil(t, v.RaccoonPoints.UsedPoints)
}

func TestRaccoonFreshBalanceWithIncompleteBills(t *testing.T) {
	for _, tc := range []struct {
		status     int
		body, code string
	}{{403, "denied", "forbidden"}, {200, "{}", ""}} {
		a := raccoonTestAccount()
		store := new(raccoonSnapshotTestStore)
		s, _ := store.restart(raccoonBalanceResponse(200, raccoonBalanceFixture), raccoonBalanceResponse(200, raccoonBillsFixture))
		first := snapshotProbe(t, s, a, true)
		s, up := store.restart(raccoonBalanceResponse(200, `{"code":0,"data":{"available_points":1}}`), raccoonBalanceResponse(tc.status, tc.body))
		live := snapshotProbe(t, s, a, true)
		require.Equal(t, tc.code, live.ErrorCode)
		require.False(t, live.RaccoonPointsCached)
		require.EqualValues(t, 1, live.RaccoonPoints.AvailablePoints)
		require.Nil(t, live.RaccoonPoints.UsedPoints)
		require.False(t, live.RaccoonPoints.UsageComplete)
		require.True(t, live.UpdatedAt.After(*first.UpdatedAt))
		require.Equal(t, 2, store.writes)
		require.Equal(t, live.UpdatedAt, snapshotProbe(t, s, a, true).UpdatedAt)
		require.Len(t, up.requests, 2)
	}
}
