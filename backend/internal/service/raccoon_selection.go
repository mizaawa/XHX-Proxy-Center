package service

import (
	"context"
	"slices"
	"sync"
)

// MaxRaccoonAttempts includes the first inference and any protocol/auth replay.
const MaxRaccoonAttempts = 5

type raccoonSelectionKey struct{}

type raccoonSelectionState struct {
	mu         sync.Mutex
	dispatches int
	groupID    int64
	candidates []Account
	loadHints  map[int64]*AccountLoadInfo
}

// WithRaccoonSelectionCache scopes the candidate snapshot and dispatch budget to
// one inbound request. Never share eligibility, capacity or decisions across tries.
func WithRaccoonSelectionCache(ctx context.Context) context.Context {
	if ctx.Value(raccoonSelectionKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, raccoonSelectionKey{}, &raccoonSelectionState{})
}

func RaccoonDispatches(ctx context.Context) int {
	state, _ := ctx.Value(raccoonSelectionKey{}).(*raccoonSelectionState)
	if state == nil {
		return 0
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.dispatches
}

func reserveRaccoonDispatch(ctx context.Context) bool {
	state, _ := ctx.Value(raccoonSelectionKey{}).(*raccoonSelectionState)
	if state == nil {
		return true
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.dispatches >= MaxRaccoonAttempts {
		return false
	}
	state.dispatches++
	return true
}

// Cache only a non-empty Raccoon snapshot that will be rechecked against
// PostgreSQL. Callers own their top-level copies, just as for a snapshot read.
func (s *OpenAIGatewayService) schedulingSnapshotAccounts(ctx context.Context, groupID *int64, platform string) ([]Account, error) {
	state, _ := ctx.Value(raccoonSelectionKey{}).(*raccoonSelectionState)
	if platform != PlatformRaccoon || state == nil || s.accountRepo == nil {
		accounts, _, err := s.schedulerSnapshot.ListSchedulableAccounts(ctx, groupID, platform, false)
		return accounts, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id := derefGroupID(groupID)
	state.mu.Lock()
	if state.groupID == id && len(state.candidates) > 0 {
		accounts := slices.Clone(state.candidates)
		state.mu.Unlock()
		return accounts, nil
	}
	state.mu.Unlock()
	accounts, _, err := s.schedulerSnapshot.ListSchedulableAccounts(ctx, groupID, platform, false)
	if err == nil && len(accounts) != 0 {
		state.mu.Lock()
		state.groupID, state.candidates, state.loadHints = id, slices.Clone(accounts), nil
		state.mu.Unlock()
	}
	return accounts, err
}

type raccoonSchedulingReader interface {
	GetRaccoonSchedulingAccount(context.Context, int64) (*Account, error)
}

func (s *OpenAIGatewayService) currentSchedulingAccount(ctx context.Context, account *Account) (*Account, error) {
	if account.IsRaccoon() {
		if reader, ok := s.accountRepo.(raccoonSchedulingReader); ok {
			return reader.GetRaccoonSchedulingAccount(ctx, account.ID)
		}
	}
	return s.accountRepo.GetByID(ctx, account.ID)
}

// Acquire before loading the full account. Capacity hints can be stale, and
// losing a slot race should cost no PostgreSQL queries.
func (s *OpenAIGatewayService) acquireRaccoonCandidate(ctx context.Context, candidate *Account, groupID *int64, platform, model string, compact bool, capability OpenAIEndpointCapability, checkChannel bool) (*AccountSelectionResult, error) {
	slot, err := s.tryAcquireAccountSlot(ctx, candidate.ID, candidate.Concurrency)
	if err != nil || slot == nil || !slot.Acquired {
		return nil, err
	}
	fresh := s.recheckSelectedOpenAIAccountFromDB(ctx, candidate, groupID, platform, model, compact, capability)
	if fresh == nil || !fresh.IsRaccoon() || (checkChannel && s.isUpstreamModelRestrictedByChannel(ctx, *groupID, fresh, model, compact)) {
		slot.ReleaseFunc()
		return nil, ctx.Err()
	}
	if fresh.Concurrency != candidate.Concurrency {
		slot.ReleaseFunc()
		slot, err = s.tryAcquireAccountSlot(ctx, fresh.ID, fresh.Concurrency)
		if err != nil || slot == nil || !slot.Acquired {
			return nil, err
		}
	}
	// The final DB read includes the proxy and credentials. Do not hydrate
	// again from a potentially older cache entry.
	return attachSelectionProfitGate(ctx, &AccountSelectionResult{
		Account: fresh, Acquired: true, ReleaseFunc: slot.ReleaseFunc,
	}), nil
}

// Reuse the load ranking only for this request. A hint can never admit a
// request: every attempt acquires a live slot and an exhausted pass refreshes
// all loads before queuing. Newly eligible IDs have no hint and are probed.
func (s *OpenAIGatewayService) accountLoadHints(ctx context.Context, groupID *int64, platform string, accounts []AccountWithConcurrency) (map[int64]*AccountLoadInfo, error) {
	state, _ := ctx.Value(raccoonSelectionKey{}).(*raccoonSelectionState)
	if platform != PlatformRaccoon || state == nil || openAICompositePoolActive(ctx) {
		return s.concurrencyService.GetAccountsLoadBatch(ctx, accounts)
	}
	id := derefGroupID(groupID)
	state.mu.Lock()
	if state.groupID == id && state.loadHints != nil {
		hints := state.loadHints
		state.mu.Unlock()
		return hints, nil
	}
	state.mu.Unlock()
	hints, err := s.concurrencyService.GetAccountsLoadBatch(ctx, accounts)
	if err == nil {
		state.mu.Lock()
		if state.groupID == id && len(state.candidates) > 0 {
			state.loadHints = hints
		}
		state.mu.Unlock()
	}
	return hints, err
}
