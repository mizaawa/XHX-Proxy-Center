package service

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/raccoonoauth"
)

// Only parsed upstream points and their original observation time are durable.
// Errors, access tokens, bill cursors and independently sampled local token totals are not.
type RaccoonPointsSnapshot struct {
	Points     raccoonoauth.PointsBalance
	ObservedAt time.Time
}

type RaccoonPointsSnapshotRepository interface {
	GetRaccoonPointsSnapshot(context.Context, int64, [sha256.Size]byte) (*RaccoonPointsSnapshot, error)
	SaveRaccoonPointsSnapshot(context.Context, int64, [sha256.Size]byte, *RaccoonPointsSnapshot) error
}

// The table is also keyed by the saved account ID. Bind to the actual bearer,
// organization and proxy selection, not editable metadata such as the model list.
// Do not use unverified JWT claims to match a replacement login to old data.
func raccoonPointsScope(a *Account, bearer string) [sha256.Size]byte {
	var proxyID int64
	if a.ProxyID != nil {
		proxyID = *a.ProxyID
	}
	return sha256.Sum256(fmt.Appendf(nil, "%q/%q/%d", bearer, a.GetCredential("office_identity"), proxyID))
}

func raccoonSnapshotOf(info *UsageInfo) *RaccoonPointsSnapshot {
	if info == nil || info.RaccoonPoints == nil || info.UpdatedAt == nil {
		return nil
	}
	return &RaccoonPointsSnapshot{Points: *info.RaccoonPoints, ObservedAt: *info.UpdatedAt}
}

// Never let an old complete bill history hide a newer balance. Completeness
// only breaks ties; used and remaining always come from one observation.
func (s *RaccoonPointsSnapshot) preferredTo(other *RaccoonPointsSnapshot) bool {
	if s == nil {
		return false
	}
	if other == nil {
		return true
	}
	if s.ObservedAt.Equal(other.ObservedAt) {
		return s.Points.UsageComplete && !other.Points.UsageComplete
	}
	return s.ObservedAt.After(other.ObservedAt)
}

func (s *RaccoonPointsSnapshot) applyCached(info *UsageInfo) {
	info.RaccoonPoints, info.UpdatedAt = &s.Points, &s.ObservedAt
	info.RaccoonStale, info.RaccoonPointsCached = true, true
}

func (s *AccountUsageService) loadRaccoonPoints(ctx context.Context, id int64, scope [sha256.Size]byte) *RaccoonPointsSnapshot {
	repo, ok := s.accountRepo.(RaccoonPointsSnapshotRepository)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	snapshot, err := repo.GetRaccoonPointsSnapshot(ctx, id, scope)
	if err != nil {
		log.Printf("Raccoon points cache: read unavailable for account %d", id)
		return nil
	}
	return snapshot
}

func (s *AccountUsageService) saveRaccoonPoints(ctx context.Context, id int64, scope [sha256.Size]byte, snapshot *RaccoonPointsSnapshot) {
	repo, ok := s.accountRepo.(RaccoonPointsSnapshotRepository)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := repo.SaveRaccoonPointsSnapshot(ctx, id, scope, snapshot); err != nil {
		log.Printf("Raccoon points cache: write unavailable for account %d; retaining memory snapshot", id)
	}
}
