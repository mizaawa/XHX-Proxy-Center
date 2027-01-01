package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/raccoonoauth"
)

type raccoonUsageCacheEntry struct {
	key         [sha256.Size]byte
	usage       *UsageInfo
	at          time.Time
	unavailable string // availability of this observation; not the identity of its quota
}

// RaccoonTokenUsage is scoped to this saved account's retained local usage logs.
// Points cannot be converted to tokens. Outbound simulated usage is never
// counted here, nor are calls made through other clients.
type RaccoonTokenUsage struct {
	OutputTokens        int64     `json:"output_tokens"`
	CacheCreationTokens int64     `json:"cache_creation_tokens"`
	CacheReadTokens     int64     `json:"cache_read_tokens"`
	Source              string    `json:"source"`
	UpdatedAt           time.Time `json:"updated_at"`
}

// Reads never discard a successful snapshot when it expires. The service worker
// refreshes it independently of open pages; explicit refreshes share singleflight.
func (s *AccountUsageService) getRaccoonUsage(ctx context.Context, a *Account, force bool) (*UsageInfo, error) {
	if a.Type != AccountTypeOAuth || a.ID <= 0 {
		return nil, fmt.Errorf("raccoon usage requires a saved OAuth account")
	}
	// Status changes invalidate freshness, not the identity that owns the last balance.
	unavailable := raccoonUsageUnavailableCode(a)
	raw, err := json.Marshal([]any{a.Credentials, a.ProxyID, a.Proxy})
	if err != nil {
		return nil, fmt.Errorf("invalid Raccoon usage identity")
	}
	key := sha256.Sum256(raw)
	scope := raccoonPointsScope(a, a.GetCredential("access_token"))
	load := func() *raccoonUsageCacheEntry {
		if s.cache != nil {
			if value, ok := s.cache.raccoonCache.Load(a.ID); ok {
				if entry, ok := value.(*raccoonUsageCacheEntry); ok && entry.key == key {
					return entry
				}
			}
		}
		return nil
	}
	cached := func() *UsageInfo {
		entry := load()
		if entry == nil || entry.unavailable != unavailable {
			return nil
		}
		failed := entry.usage.Error != "" || entry.usage.RaccoonStale || (entry.usage.RaccoonPoints != nil && !entry.usage.RaccoonPoints.UsageComplete)
		// Respect upstream error backoff even for manual refreshes.
		if failed && time.Since(entry.at) < apiErrorCacheTTL {
			copy := *entry.usage
			return &copy
		}
		if force || failed {
			// After the error backoff, a passive read retries instead of
			// serving the failed observation until the next manual refresh.
			return nil
		}
		if entry.usage.RaccoonPoints != nil || entry.usage.RaccoonTokenUsage != nil {
			copy := *entry.usage
			if time.Since(entry.at) >= raccoonUsageRefreshInterval {
				copy.RaccoonStale = true
				copy.RaccoonPointsCached = copy.RaccoonPoints != nil
			}
			return &copy
		}
		return nil
	}
	if value := cached(); value != nil {
		return value, nil
	}
	// A cold card can show the durable snapshot while the startup worker is
	// probing. Do not put this read into the error backoff or block a manual refresh.
	if !force && unavailable == "" && load() == nil {
		if disk := s.loadRaccoonPoints(ctx, a.ID, scope); disk != nil {
			info := &UsageInfo{Source: "passive"}
			disk.applyCached(info)
			s.attachRaccoonTokenUsage(ctx, a.ID, info, nil)
			return info, nil
		}
	}
	fetch := func() (*UsageInfo, error) {
		if value := cached(); value != nil {
			return value, nil
		}
		previous := load()
		usage, observedScope := s.fetchRaccoonUsage(ctx, a)
		live := raccoonSnapshotOf(usage)
		best := live
		if live == nil || !live.Points.UsageComplete {
			if previous != nil && observedScope == scope {
				if old := raccoonSnapshotOf(previous.usage); old.preferredTo(best) {
					best = old
				}
			}
			if disk := s.loadRaccoonPoints(ctx, a.ID, observedScope); disk.preferredTo(best) {
				best = disk
			}
		}
		if best != live {
			best.applyCached(usage)
		} else if live != nil {
			s.saveRaccoonPoints(ctx, a.ID, observedScope, live)
		}
		s.attachRaccoonTokenUsage(ctx, a.ID, usage, previous)
		if s.cache != nil && observedScope == scope {
			s.cache.raccoonCache.Store(a.ID, &raccoonUsageCacheEntry{key: key, usage: usage, at: time.Now(), unavailable: unavailable})
		}
		return usage, nil
	}
	if s.cache == nil {
		return fetch()
	}
	value, err, _ := s.cache.raccoonFlight.Do(fmt.Sprintf("%d:%x:%s", a.ID, key, unavailable), func() (any, error) { return fetch() })
	if err != nil {
		return nil, err
	}
	usage, ok := value.(*UsageInfo)
	if !ok {
		return nil, fmt.Errorf("invalid Raccoon usage cache result")
	}
	copy := *usage
	return &copy, nil
}

func (s *AccountUsageService) attachRaccoonTokenUsage(ctx context.Context, id int64, usage *UsageInfo, previous *raccoonUsageCacheEntry) {
	if s.usageLogRepo != nil {
		statsCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		now := time.Now().UTC()
		stats, statsErr := s.usageLogRepo.GetAccountStatsAggregated(statsCtx, id, time.Time{}, now)
		cancel()
		if statsErr == nil && stats != nil && stats.TotalOutputTokens >= 0 && stats.TotalCacheCreationTokens >= 0 && stats.TotalCacheReadTokens >= 0 {
			usage.RaccoonTokenUsage = &RaccoonTokenUsage{OutputTokens: stats.TotalOutputTokens, CacheCreationTokens: stats.TotalCacheCreationTokens, CacheReadTokens: stats.TotalCacheReadTokens, Source: "local_usage_logs", UpdatedAt: now}
		} else if previous != nil && previous.usage.RaccoonTokenUsage != nil {
			usage.RaccoonTokenUsage = previous.usage.RaccoonTokenUsage
			usage.RaccoonStale = true
		}
	}
}

func raccoonUsageFailure(code, message string) *UsageInfo {
	return &UsageInfo{Source: "active", ErrorCode: code, Error: message, NeedsReauth: code == "unauthenticated"}
}

func (s *AccountUsageService) readRaccoonPoints(ctx context.Context, a *Account, token, endpoint string) ([]byte, *UsageInfo) {
	fail := raccoonUsageFailure
	operation, _, _ := strings.Cut(endpoint, "?")
	key := raccoonAuxiliaryScope(a, operation)
	if s.raccoonGateway.raccoonAuxiliary.active(key, time.Now()) {
		return nil, fail("rate_limited", "Raccoon points query rate limited, try later")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fail("configuration_error", "Cannot create Raccoon points request")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if err := applyRaccoonHeaders(req, a); err != nil {
		return nil, fail("configuration_error", "Invalid Raccoon account identity")
	}
	applyRaccoonPointsHeaders(req)
	resp, err := (raccoonAccountTransport{s.raccoonGateway.httpUpstream, a}).RoundTrip(req)
	if err != nil {
		return nil, fail("network_error", "Raccoon points request failed")
	}
	if resp == nil || resp.Body == nil {
		return nil, fail("invalid_response", "Raccoon points response has no body")
	}
	defer func() { _ = resp.Body.Close() }()
	const maxBody = 1024 * 1024
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(body) > maxBody {
		return nil, fail("invalid_response", "Invalid Raccoon points response")
	}
	if raccoonoauth.IsClientRestriction(resp.StatusCode, body) {
		if _, err := s.raccoonGateway.cooldownRaccoonRestriction(ctx, a, resp.Header); err != nil {
			return nil, fail("account_restricted", "Raccoon account restricted (200109); failed to persist cooldown")
		}
		return nil, fail("account_restricted", RaccoonRestrictionMessage)
	}
	if raccoonoauth.IsTransientRateLimit(resp.StatusCode, resp.Header, body) {
		s.raccoonGateway.raccoonAuxiliary.record(ctx, s.raccoonGateway, a, key, resp.Header)
		return nil, fail("rate_limited", "Raccoon points query rate limited, try later")
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return nil, fail("unauthenticated", "Raccoon login expired; sign in again")
	case http.StatusForbidden:
		return nil, fail("forbidden", RaccoonForbiddenMessage)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fail("upstream_error", fmt.Sprintf("Raccoon points HTTP %d", resp.StatusCode))
	}
	return body, nil
}

func raccoonUsageCredentialError(err error) (string, string) {
	if errors.Is(err, raccoonoauth.ErrLoginRequired) {
		return "unauthenticated", "Raccoon login expired; sign in again"
	}
	if errors.Is(err, raccoonoauth.ErrRateLimited) {
		return "rate_limited", raccoonoauth.ErrRateLimited.Error()
	}
	if raccoonStatusForbidden(err) {
		return "forbidden", RaccoonForbiddenMessage
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return "upstream_error", "Raccoon credential refresh timed out"
	}
	message := err.Error()
	switch {
	case strings.Contains(message, "being refreshed"):
		return "upstream_error", "Raccoon credentials are being refreshed; refresh later"
	case strings.Contains(message, "account unavailable"),
		strings.Contains(message, "no longer schedulable"),
		strings.Contains(message, "account changed during refresh"):
		return "account_unavailable", "Raccoon account is paused or unavailable"
	case strings.Contains(message, "repository unavailable"):
		return "configuration_error", "Raccoon credential refresh is not configured"
	}
	return "upstream_error", "Raccoon credential validation failed; refresh later"
}

func raccoonUsageUnavailableCode(a *Account) string {
	if a.IsRateLimited() {
		if raccoonRestrictionPending(a) {
			return "account_restricted"
		}
		return "rate_limited"
	}
	if a.IsActive() && a.Schedulable {
		return ""
	}
	if a.Status == StatusError {
		switch a.ErrorMessage {
		case RaccoonRestrictionMessage:
			return "account_restricted"
		}
	}
	return "account_unavailable"
}

func (s *AccountUsageService) fetchRaccoonUsage(ctx context.Context, a *Account) (*UsageInfo, [sha256.Size]byte) {
	scope := raccoonPointsScope(a, a.GetCredential("access_token"))
	if code := raccoonUsageUnavailableCode(a); code != "" {
		if code == "account_restricted" {
			return raccoonUsageFailure(code, RaccoonRestrictionMessage), scope
		}
		if code == "rate_limited" {
			return raccoonUsageFailure(code, raccoonoauth.ErrRateLimited.Error()), scope
		}
		return raccoonUsageFailure(code, "Raccoon account is paused or unavailable"), scope
	}
	if s.raccoonGateway == nil {
		return raccoonUsageFailure("configuration_error", "Raccoon usage service unavailable"), scope
	}
	// Leave time within the admin client's 30s timeout for the local fallback and token stats.
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	attempt, token, err := s.raccoonGateway.raccoonDispatchCredential(ctx, a, "")
	if errors.Is(err, raccoonoauth.ErrAccountRestricted) {
		return raccoonUsageFailure("account_restricted", RaccoonRestrictionMessage), scope
	}
	if err != nil {
		code, message := raccoonUsageCredentialError(err)
		return raccoonUsageFailure(code, message), scope
	}
	// A successful OAuth refresh may have selected a new bearer while probing.
	return s.fetchRaccoonPoints(ctx, attempt, token), raccoonPointsScope(attempt, token)
}

func (s *AccountUsageService) fetchRaccoonPoints(ctx context.Context, a *Account, token string) *UsageInfo {
	body, failure := s.readRaccoonPoints(ctx, a, token, raccoonoauth.PointsBalanceURL)
	if failure != nil {
		return failure
	}
	balance, err := raccoonoauth.ParsePointsBalance(body)
	if err != nil {
		return raccoonUsageFailure("invalid_response", "Raccoon returned an invalid or unsuccessful balance")
	}
	now := time.Now().UTC()
	// Only a validated, live balance can change scheduling. Bills, passive reads
	// and fallback snapshots are not evidence of either depletion or recovery.
	exhausted := balance.AvailablePoints == 0 || (balance.TotalChargeablePoints != nil && *balance.TotalChargeablePoints == 0)
	if err := s.raccoonGateway.reconcileRaccoonPoints(ctx, a, exhausted); err != nil {
		log.Printf("Raccoon points: failed to reconcile cooldown for account %d", a.ID)
	}
	info := &UsageInfo{Source: "active", UpdatedAt: &now, RaccoonPoints: balance}
	// Sum negative points over the complete upstream bill window. Positive grants
	// are not usage; grouped bills are counted once. Never infer a lifetime quota.
	seenBills := map[string]bool{}
	seenCursors := map[string]bool{}
	cursor := ""
	used := int64(0)
	for page := 0; page < 50; page++ {
		// Match desktop 1.3.9 getBills exactly: limit 20, type=all, then cursor.
		endpoint := raccoonoauth.PointsBillsURL + "?paging.limit=20&type=all"
		if cursor != "" {
			endpoint += "&cursor=" + url.QueryEscape(cursor)
		}
		body, failure = s.readRaccoonPoints(ctx, a, token, endpoint)
		if failure != nil {
			// Keep the observed balance and failure reason, leaving used points unknown.
			info.ErrorCode, info.Error, info.NeedsReauth = failure.ErrorCode, failure.Error, failure.NeedsReauth
			return info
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
