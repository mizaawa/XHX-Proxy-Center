package service

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/Wei-Shaw/sub2api/internal/pkg/raccoonoauth"
)

// RaccoonForbiddenMessage deliberately excludes upstream bodies and tokens.
const RaccoonForbiddenMessage = "Raccoon upstream denied access (HTTP 403); scheduling disabled."

var errRaccoonUpstreamForbidden = errors.New("raccoon upstream HTTP 403")

// SetRaccoonOAuthForbiddenIfUnchanged disables scheduling only for the exact
// credential and proxy generation that received HTTP 403.
type RaccoonForbiddenRepository interface {
	SetRaccoonOAuthForbiddenIfUnchanged(context.Context, int64, map[string]any, *int64, string) (bool, error)
}

func raccoonForbiddenResponse(status int, body []byte) bool {
	return status == http.StatusForbidden && !isCloudflareBotBlockResponse(body)
}

func raccoonStatusForbidden(err error) bool {
	var statusErr *raccoonoauth.StatusError
	return errors.As(err, &statusErr) && statusErr.Status == http.StatusForbidden && !statusErr.ClientBlocked
}

func disableRaccoonForbidden(ctx context.Context, repo AccountRepository, attempted *Account, source string) (bool, error) {
	if repo == nil || attempted == nil || !attempted.IsRaccoon() || attempted.Type != AccountTypeOAuth || attempted.ID <= 0 {
		return false, nil
	}
	cas, ok := repo.(RaccoonForbiddenRepository)
	if !ok {
		return false, nil
	}
	stateCtx, cancel := openAIAccountStateContext(ctx)
	defer cancel()
	applied, err := cas.SetRaccoonOAuthForbiddenIfUnchanged(stateCtx, attempted.ID, attempted.Credentials, attempted.ProxyID, RaccoonForbiddenMessage)
	if err != nil {
		slog.Warn("raccoon_forbidden_disable_failed", "account_id", attempted.ID, "source", source)
		return false, err
	}
	if applied {
		slog.Warn("raccoon_forbidden_scheduling_disabled", "account_id", attempted.ID, "source", source)
	}
	return applied, nil
}

func (s *OpenAIGatewayService) disableRaccoonForbidden(ctx context.Context, attempted *Account, source string) bool {
	if s == nil {
		return false
	}
	applied, _ := disableRaccoonForbidden(ctx, s.accountRepo, attempted, source)
	return applied
}
