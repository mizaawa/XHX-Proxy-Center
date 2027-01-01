package service

import (
	"errors"
	"net/http"

	"github.com/Wei-Shaw/sub2api/internal/pkg/raccoonoauth"
)

// RaccoonForbiddenMessage deliberately excludes upstream bodies and tokens.
const RaccoonForbiddenMessage = "Raccoon denied this request (HTTP 403)."

var errRaccoonUpstreamForbidden = errors.New("raccoon upstream HTTP 403")

func raccoonForbiddenResponse(status int, body []byte) bool {
	return status == http.StatusForbidden && !isCloudflareBotBlockResponse(body)
}

func raccoonStatusForbidden(err error) bool {
	var statusErr *raccoonoauth.StatusError
	return !errors.Is(err, raccoonoauth.ErrAccountRestricted) && !errors.Is(err, raccoonoauth.ErrRateLimited) && errors.As(err, &statusErr) && statusErr.Status == http.StatusForbidden && !statusErr.ClientBlocked
}

// OAuth has already recorded any cooldown against the attempted login.
// Do not feed the original 401 into generic authentication failure handling.
func raccoonCredentialFailure(err error) *UpstreamFailoverError {
	switch {
	case errors.Is(err, raccoonoauth.ErrAccountRestricted):
		return &UpstreamFailoverError{StatusCode: http.StatusTooManyRequests, NextAccountAction: NextAccountStop}
	case errors.Is(err, raccoonoauth.ErrRateLimited):
		return &UpstreamFailoverError{StatusCode: http.StatusTooManyRequests, NextAccountAction: NextAccountRetry}
	case raccoonStatusForbidden(err):
		return &UpstreamFailoverError{StatusCode: http.StatusForbidden, NextAccountAction: NextAccountRetry}
	}
	return nil
}
