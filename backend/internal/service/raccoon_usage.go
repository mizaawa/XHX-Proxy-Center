package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/raccoonoauth"
)

type raccoonUsageCacheEntry struct {
	key   [sha256.Size]byte
	usage *UsageInfo
	at    time.Time
}

func (s *AccountUsageService) getRaccoonUsage(ctx context.Context, a *Account, force bool) (*UsageInfo, error) {
	if a.Type != AccountTypeOAuth || a.ID <= 0 {
		return nil, fmt.Errorf("raccoon usage requires a saved OAuth account")
	}
	if s.raccoonGateway == nil {
		return nil, fmt.Errorf("raccoon usage service unavailable")
	}
	// Credential / organization / proxy changes must never reuse a previous balance.
	raw, err := json.Marshal([]any{a.Credentials, a.ProxyID, a.Proxy, a.Status, a.Schedulable})
	if err != nil {
		return nil, fmt.Errorf("invalid Raccoon usage identity")
	}
	key := sha256.Sum256(raw)
	cached := func() *UsageInfo {
		if s.cache == nil {
			return nil
		}
		value, ok := s.cache.raccoonCache.Load(a.ID)
		if !ok {
			return nil
		}
		entry, ok := value.(*raccoonUsageCacheEntry)
		if !ok || entry.key != key {
			return nil
		}
		ttl := apiCacheTTL
		if entry.usage.Error != "" || (entry.usage.RaccoonPoints != nil && !entry.usage.RaccoonPoints.UsageComplete) {
			ttl = apiErrorCacheTTL
		} else if force {
			return nil
		}
		if time.Since(entry.at) >= ttl {
			return nil
		}
		return entry.usage
	}
	if value := cached(); value != nil {
		return value, nil
	}
	fetch := func() (*UsageInfo, error) {
		if value := cached(); value != nil {
			return value, nil
		}
		usage := s.fetchRaccoonUsage(ctx, a)
		if s.cache != nil {
			s.cache.raccoonCache.Store(a.ID, &raccoonUsageCacheEntry{key, usage, time.Now()})
		}
		return usage, nil
	}
	if s.cache == nil {
		return fetch()
	}
	value, e, _ := s.cache.raccoonFlight.Do(fmt.Sprintf("%d:%x", a.ID, key), func() (any, error) { return fetch() })
	if e != nil {
		return nil, e
	}
	usage, ok := value.(*UsageInfo)
	if !ok {
		return nil, fmt.Errorf("invalid Raccoon usage cache result")
	}
	return usage, nil
}

func raccoonUsageFailure(code, message string) *UsageInfo {
	return &UsageInfo{Source: "active", ErrorCode: code, Error: message, NeedsReauth: code == "unauthenticated"}
}

func (s *AccountUsageService) readRaccoonPoints(ctx context.Context, a *Account, token, endpoint string) ([]byte, *UsageInfo) {
	fail := raccoonUsageFailure
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fail("configuration_error", "Cannot create Raccoon points request")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if err := applyRaccoonHeaders(req, a); err != nil {
		return nil, fail("configuration_error", "Invalid Raccoon account identity")
	}
	resp, err := (raccoonAccountTransport{s.raccoonGateway.httpUpstream, a}).RoundTrip(req)
	if err != nil {
		return nil, fail("network_error", "Raccoon points request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	const maxBody = 1024 * 1024
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(body) > maxBody {
		return nil, fail("invalid_response", "Invalid Raccoon points response")
	}
	if raccoonoauth.IsClientRestriction(resp.StatusCode, body) {
		attempted := snapshotOAuthRefreshAccount(a)
		attempted.Credentials["access_token"] = token
		if _, err := s.raccoonGateway.quarantineRaccoonRestriction(ctx, attempted); err != nil {
			return nil, fail("account_restricted", "Raccoon account restricted (200109); failed to persist paused state")
		}
		return nil, fail("account_restricted", RaccoonRestrictionMessage)
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return nil, fail("unauthenticated", "Raccoon login expired; sign in again")
	case http.StatusForbidden:
		return nil, fail("forbidden", "Raccoon denied access to points")
	case http.StatusTooManyRequests:
		return nil, fail("rate_limited", "Raccoon points query rate limited; try later")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fail("upstream_error", fmt.Sprintf("Raccoon points HTTP %d", resp.StatusCode))
	}
	return body, nil
}

func (s *AccountUsageService) fetchRaccoonUsage(ctx context.Context, a *Account) *UsageInfo {
	if !a.IsActive() || !a.Schedulable {
		return raccoonUsageFailure("account_unavailable", "Raccoon account is paused or unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	token, err := s.raccoonGateway.getRaccoonAccessToken(ctx, a, "")
	if err != nil {
		return raccoonUsageFailure("unauthenticated", "Raccoon credentials unavailable; check the account login state")
	}
	body, failure := s.readRaccoonPoints(ctx, a, token, raccoonoauth.PointsBalanceURL)
	if failure != nil {
		return failure
	}
	balance, err := raccoonoauth.ParsePointsBalance(body)
	if err != nil {
		return raccoonUsageFailure("invalid_response", "Raccoon returned an invalid or unsuccessful balance")
	}
	now := time.Now()
	info := &UsageInfo{Source: "active", UpdatedAt: &now, RaccoonPoints: balance}
	// Sum negative points over the complete upstream bill window. Positive grants
	// are not usage; grouped bills are counted once. Never infer a lifetime quota.
	seenBills := map[string]bool{}
	seenCursors := map[string]bool{}
	cursor := ""
	used := int64(0)
	for page := 0; page < 50; page++ {
		query := url.Values{"paging.limit": {"100"}, "type": {"all"}}
		if cursor != "" {
			query.Set("cursor", cursor)
		}
		body, failure = s.readRaccoonPoints(ctx, a, token, raccoonoauth.PointsBillsURL+"?"+query.Encode())
		if failure != nil {
			if failure.ErrorCode == "account_restricted" || failure.ErrorCode == "unauthenticated" || failure.ErrorCode == "forbidden" {
				return failure
			}
			return info // valid balance, incomplete history: the UI must not show a fake 0%.
		}
		bills, err := raccoonoauth.ParsePointsBills(body)
		if err != nil {
			return info
		}
		if page == 0 {
			balance.UsageWindowStart, balance.UsageWindowEnd = raccoonoauth.PointsBillWindow(bills.NextCursor)
		}
		added := 0
		for _, bill := range bills.Items {
			id := bill.GroupID
			if id == "" {
				id = bill.BillID
			}
			if seenBills[id] {
				continue
			}
			seenBills[id] = true
			added++
			if *bill.Points < 0 {
				debit := -*bill.Points
				if debit > 9007199254740991-used-balance.AvailablePoints {
					return info
				}
				used += debit
			}
		}
		if !bills.HasMore {
			balance.UsedPoints = &used
			balance.UsageComplete = true
			return info
		}
		if added == 0 || seenCursors[bills.NextCursor] {
			return info
		}
		seenCursors[bills.NextCursor] = true
		cursor = bills.NextCursor
	}
	return info
}
