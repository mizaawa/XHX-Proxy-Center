package service

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	RaccoonPointsExhaustedReason GatewayFailureReason = "raccoon_points_exhausted"
	RaccoonPointsCooldownReason                       = "raccoon_points_exhausted: 积分余额不足，暂时停止调度"
	raccoonPointsCooldown                             = 30 * time.Minute
)

// nil until releases only a points hold in the exact observed generation.
type RaccoonPointsCooldownRepository interface {
	UpdateRaccoonPointsCooldownIfUnchanged(ctx context.Context, attempted *Account, until *time.Time) (bool, error)
}

func raccoonPointsPaused(a *Account) bool {
	return a.IsRaccoon() && a.TempUnschedulableReason == RaccoonPointsCooldownReason && a.TempUnschedulableUntil != nil && time.Now().Before(*a.TempUnschedulableUntil)
}

// Keep the manual scheduling flag enabled: the independent balance worker must
// be able to observe a top-up. Never overwrite or clear an unrelated hold.
func (s *OpenAIGatewayService) reconcileRaccoonPoints(ctx context.Context, a *Account, exhausted bool) error {
	if !a.IsRaccoon() || a.Type != AccountTypeOAuth || a.ID <= 0 {
		return nil
	}
	now := time.Now()
	active := a.TempUnschedulableUntil != nil && now.Before(*a.TempUnschedulableUntil)
	own := a.TempUnschedulableReason == RaccoonPointsCooldownReason
	var until *time.Time
	if exhausted {
		// Renew only near expiry, not on every five-minute poll.
		if active && (!own || a.TempUnschedulableUntil.After(now.Add(2*raccoonUsageRefreshInterval))) {
			return nil
		}
		reset := now.Add(raccoonPointsCooldown)
		until = &reset
	} else if !own || a.TempUnschedulableUntil == nil {
		return nil
	}
	repo, ok := s.accountRepo.(RaccoonPointsCooldownRepository)
	if !ok {
		return errors.New("raccoon points cooldown repository unavailable")
	}
	stateCtx, cancel := openAIAccountStateContext(ctx)
	defer cancel()
	changed, err := repo.UpdateRaccoonPointsCooldownIfUnchanged(stateCtx, a, until)
	if err != nil || !changed {
		return err
	}
	if limits := s.rateLimitService; limits != nil {
		if limits.tempUnschedCache != nil {
			if err := limits.tempUnschedCache.DeleteTempUnsched(stateCtx, a.ID); err != nil {
				slog.Warn("raccoon_points_cooldown_cache_delete_failed", "account_id", a.ID)
			}
		}
		if until != nil {
			limits.notifyAccountSchedulingBlocked(a, *until, RaccoonPointsCooldownReason)
		} else {
			limits.notifyAccountSchedulingBlockCleared(a.ID)
		}
	}
	return nil
}

func raccoonPointsFailover(c *gin.Context) *UpstreamFailoverError {
	action := NextAccountRetry
	if c != nil && IsResponseCommitted(c) {
		action = NextAccountStop
	}
	return &UpstreamFailoverError{
		StatusCode:        http.StatusBadRequest,
		Stage:             GatewayFailureStageAccountAuth,
		Scope:             GatewayFailureScopeAccount,
		Reason:            RaccoonPointsExhaustedReason,
		NextAccountAction: action,
	}
}
