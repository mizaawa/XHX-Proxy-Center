package service

import (
	"context"
	"log"
	"sync"
	"time"
)

const raccoonUsageRefreshInterval = 5 * time.Minute

// StartRaccoonUsageRefresh warms saved OAuth accounts on startup and then every
// five minutes. It runs without an open browser and never overlaps sweeps.
func (s *AccountUsageService) StartRaccoonUsageRefresh() {
	s.raccoonLifecycleMu.Lock()
	defer s.raccoonLifecycleMu.Unlock()
	if s.raccoonStopped || s.raccoonDone != nil || s.accountRepo == nil || s.raccoonGateway == nil || s.cache == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.raccoonCancel = cancel
	s.raccoonDone = make(chan struct{})
	go func() {
		defer close(s.raccoonDone)
		ticker := time.NewTicker(raccoonUsageRefreshInterval)
		defer ticker.Stop()
		s.runRaccoonUsageRefresh(ctx, ticker.C)
	}()
}

func (s *AccountUsageService) StopRaccoonUsageRefresh() {
	s.raccoonLifecycleMu.Lock()
	s.raccoonStopped = true
	cancel, done := s.raccoonCancel, s.raccoonDone
	s.raccoonLifecycleMu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

func (s *AccountUsageService) runRaccoonUsageRefresh(ctx context.Context, ticks <-chan time.Time) {
	for {
		if ctx.Err() != nil {
			return
		}
		s.refreshRaccoonUsageAccounts(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
	}
}

func (s *AccountUsageService) refreshRaccoonUsageAccounts(ctx context.Context) {
	listCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	accounts, err := s.accountRepo.ListByPlatform(listCtx, PlatformRaccoon)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			log.Print("Raccoon usage refresh: account list unavailable; retaining snapshots")
		}
		return
	}
	// Keep a slow account from blocking all others without flooding the provider.
	jobs := make(chan *Account)
	var wg sync.WaitGroup
	for range min(4, len(accounts)) {
		wg.Go(func() {
			for a := range jobs {
				refreshCtx, stop := context.WithTimeout(ctx, 35*time.Second)
				_, _ = s.getRaccoonUsage(refreshCtx, a, true)
				stop()
			}
		})
	}
	defer wg.Wait()
	defer close(jobs)
	for i := range accounts {
		a := &accounts[i]
		if a.Platform != PlatformRaccoon || a.Type != AccountTypeOAuth || a.ID <= 0 || !a.IsActive() || !a.Schedulable {
			continue
		}
		select {
		case jobs <- a:
		case <-ctx.Done():
			return
		}
	}
}
