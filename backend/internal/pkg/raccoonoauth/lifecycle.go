package raccoonoauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	ErrLoginRequired     = errors.New("raccoon session requires sign-in")
	ErrSessionChanged    = errors.New("raccoon account changed during refresh")
	ErrRateLimited       = errors.New("raccoon upstream rate limited this request")
	ErrAccountRestricted = errors.New("raccoon account restricted by upstream (200109); credential validation required")
)

// StatusError carries only safe protocol metadata, never upstream bodies or tokens.
type StatusError struct {
	Status        int
	RetryAfter    time.Duration
	ClientBlocked bool
}

func (e *StatusError) Error() string { return fmt.Sprintf("Raccoon upstream HTTP %d", e.Status) }

// ParseCredentials accepts an explicitly imported native credential pair. JWT
// claims only drive expiry: they do not prove identity or validate a signature.
func ParseCredentials(access, refresh string, now time.Time) (*Credentials, error) {
	raw, err := json.Marshal(map[string]any{"code": 0, "data": map[string]string{"access_token": access, "refresh_token": refresh}})
	if err != nil {
		return nil, ErrTokenResponse
	}
	return decodeCredentials(raw, now)
}

// NeedsRefresh follows accountState.js: IAM has no early refresh window and
// cannot use the legacy refresh grant. Unknown legacy expiry requires validation.
func (c Credentials) NeedsRefresh(now time.Time) bool {
	if c.ExpiresAt.IsZero() {
		return true
	}
	window := 300 * time.Second
	if c.IAM {
		window = 0
	}
	return !c.ExpiresAt.After(now.Add(window))
}

func retryDelay(value string, now time.Time) time.Duration {
	if n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 32); err == nil && n >= 0 {
		return time.Duration(n) * time.Second
	}
	if date, err := http.ParseTime(value); err == nil && date.After(now) {
		return date.Sub(now)
	}
	return 0
}

type accountBusinessError int

func (e accountBusinessError) Error() string { return "Raccoon account service rejected request" }

// accountRequest keeps the caller's proxy transport, but no cookie jar,
// redirects, implicit refresh retries, or provider-supplied diagnostic bodies.
func accountRequest(ctx context.Context, client *http.Client, method, path, access string, body any) ([]byte, error) {
	if client == nil {
		return nil, ErrClientRequired
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, ErrTokenResponse
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, desktopOrigin+path, reader)
	if err != nil {
		return nil, ErrExchange
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+access)
	safe := *client
	safe.Jar = nil
	safe.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if safe.Timeout <= 0 || safe.Timeout > 15*time.Second {
		safe.Timeout = 15 * time.Second
	}
	resp, err := safe.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrExchange
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || len(raw) > maxResponseBytes {
		return nil, ErrTokenResponse
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, ErrLoginRequired
	}
	if resp.StatusCode != http.StatusOK {
		status := &StatusError{
			Status:        resp.StatusCode,
			RetryAfter:    retryDelay(resp.Header.Get("Retry-After"), time.Now()),
			ClientBlocked: resp.StatusCode == http.StatusForbidden && IsCloudflareBotBlockResponse(raw),
		}
		if IsClientRestriction(resp.StatusCode, raw) {
			return nil, errors.Join(ErrAccountRestricted, status)
		}
		if IsTransientRateLimit(resp.StatusCode, resp.Header, raw) {
			return nil, errors.Join(ErrRateLimited, status)
		}
		return nil, status
	}
	var envelope struct {
		Code *int `json:"code"`
	}
	if json.Unmarshal(raw, &envelope) != nil || envelope.Code == nil {
		return nil, ErrTokenResponse
	}
	if *envelope.Code == 200003 || *envelope.Code == 200009 {
		return nil, ErrLoginRequired
	}
	if *envelope.Code != 0 {
		return nil, accountBusinessError(*envelope.Code)
	}
	return raw, nil
}

// RefreshCredentials reproduces accountRequests.js (Bearer access token + a
// refresh_token JSON body). IAM never calls /refresh. A missing rotated refresh
// token retains the previous legacy grant; migration to IAM discards it.
// A non-nil result together with an error is an already-rotated IAM credential
// awaiting validation. Persist it as pending; never replay the consumed grant.
func RefreshCredentials(ctx context.Context, client *http.Client, current Credentials) (*Credentials, error) {
	parsed, err := ParseCredentials(current.AccessToken, current.RefreshToken, time.Unix(0, 0))
	if err != nil {
		return nil, err
	}
	if parsed.IAM || current.RefreshToken == "" {
		return nil, ErrLoginRequired
	}
	raw, err := accountRequest(ctx, client, http.MethodPost, "/api/web/auth/v1/refresh", current.AccessToken, map[string]string{"refresh_token": current.RefreshToken})
	if err != nil {
		return nil, err
	}
	var env struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if json.Unmarshal(raw, &env) != nil {
		return nil, ErrTokenResponse
	}
	var access string
	if json.Unmarshal(env.Data["access_token"], &access) != nil {
		return nil, ErrTokenResponse
	}
	next, err := ParseCredentials(access, current.RefreshToken, time.Now())
	if err != nil {
		return nil, err
	}
	if !next.IAM {
		if value, exists := env.Data["refresh_token"]; exists {
			var refresh string
			if json.Unmarshal(value, &refresh) != nil {
				return nil, ErrTokenResponse
			}
			next, err = ParseCredentials(access, refresh, time.Now())
			if err != nil {
				return nil, err
			}
		}
		if !next.ExpiresAt.IsZero() && !next.ExpiresAt.After(time.Now()) {
			return nil, ErrTokenResponse
		}
	}
	next.OfficeIdentity, next.OfficeOrgName, next.OfficeOrgRole = current.OfficeIdentity, current.OfficeOrgName, current.OfficeOrgRole

	if next.IAM {
		// Keep the irreversible rotation even when optional validation is unavailable.
		if err = validateIAMSession(ctx, client, next.AccessToken); err != nil {
			return next, err
		}
	}
	return next, nil
}

func validateIAMSession(ctx context.Context, client *http.Client, access string) error {
	_, err := accountRequest(ctx, client, http.MethodGet, "/api/web/auth/v1/user_info", access, nil)
	if err == accountBusinessError(200901) {
		if _, err = accountRequest(ctx, client, http.MethodPost, "/api/web/auth/v1/iam/confirm", access, struct{}{}); err != nil {
			return err
		}
		_, err = accountRequest(ctx, client, http.MethodGet, "/api/web/auth/v1/user_info", access, nil)
	}
	return err
}

type refreshFlight struct {
	generation uint64
	done       chan struct{}
	cancel     context.CancelFunc
	err        error
}

// Session is one account's in-memory coordinator. Persistence belongs to the
// gateway account repository, never the installed desktop auth.json. Replace
// cancels obsolete refresh work; completion checks the account generation.
type Session struct {
	mu           sync.Mutex
	client       *http.Client
	credentials  Credentials
	generation   uint64
	flight       *refreshFlight
	now          func() time.Time
	blockedUntil time.Time
	lastError    error
}

func NewSession(client *http.Client, credentials Credentials) (*Session, error) {
	if client == nil {
		return nil, ErrClientRequired
	}
	parsed, err := ParseCredentials(credentials.AccessToken, credentials.RefreshToken, time.Now())
	if err != nil {
		return nil, err
	}
	parsed.OfficeIdentity, parsed.OfficeOrgName, parsed.OfficeOrgRole = credentials.OfficeIdentity, credentials.OfficeOrgName, credentials.OfficeOrgRole
	return &Session{client: client, credentials: *parsed, now: time.Now}, nil
}
func (s *Session) Replace(credentials Credentials) error {
	parsed, err := ParseCredentials(credentials.AccessToken, credentials.RefreshToken, s.now())
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.generation++
	parsed.OfficeIdentity, parsed.OfficeOrgName, parsed.OfficeOrgRole = credentials.OfficeIdentity, credentials.OfficeOrgName, credentials.OfficeOrgRole
	s.credentials = *parsed
	s.blockedUntil = time.Time{}
	s.lastError = nil
	if s.flight != nil {
		s.flight.cancel()
		s.flight = nil
	}
	return nil
}
func (s *Session) Credentials() Credentials { s.mu.Lock(); defer s.mu.Unlock(); return s.credentials }

// AccessToken retries credential acquisition, not inference. rejectedToken may
// request one refresh after a 401; an old 401 cannot invalidate a newer token.
// Cancelling one waiter does not cancel a refresh shared by other callers.
func (s *Session) AccessToken(ctx context.Context, rejectedToken string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	s.mu.Lock()
	c := s.credentials
	rejected := rejectedToken != "" && rejectedToken == c.AccessToken
	if !rejected && !c.NeedsRefresh(s.now()) {
		s.mu.Unlock()
		return c.AccessToken, nil
	}
	if c.IAM || c.AccessToken == "" || c.RefreshToken == "" {
		if c.IAM {
			s.credentials = Credentials{}
		}
		s.mu.Unlock()
		return "", ErrLoginRequired
	}
	if s.lastError != nil && s.now().Before(s.blockedUntil) {
		err := s.lastError
		s.mu.Unlock()
		return "", err
	}
	f := s.flight
	if f == nil {
		op, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		f = &refreshFlight{done: make(chan struct{}), cancel: cancel, generation: s.generation}
		s.flight = f
		generation := s.generation
		go func() {
			next, err := RefreshCredentials(op, s.client, c)
			cancel()
			s.mu.Lock()
			if generation != s.generation {
				err = ErrSessionChanged
			} else if err == nil {
				s.credentials = *next
				s.lastError = nil
				s.blockedUntil = time.Time{}
			} else {
				s.lastError = err
				delay := time.Second
				var status *StatusError
				if errors.As(err, &status) && status.RetryAfter > delay {
					delay = status.RetryAfter
				}
				s.blockedUntil = s.now().Add(delay)
				if next != nil || errors.Is(err, ErrLoginRequired) {
					s.credentials = Credentials{}
				}
			}
			if s.flight == f {
				s.flight = nil
			}
			f.err = err
			close(f.done)
			s.mu.Unlock()
		}()
	}
	s.mu.Unlock()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-f.done:
	}
	if f.err != nil {
		return "", f.err
	}
	// Return the just-validated token even for an opaque token / short TTL.
	// Rechecking NeedsRefresh here would otherwise create a refresh loop.
	s.mu.Lock()
	if f.generation != s.generation {
		s.mu.Unlock()
		return "", ErrSessionChanged
	}
	token := s.credentials.AccessToken
	s.mu.Unlock()
	return token, nil
}

// ImportNativeCredentials parses an explicitly supplied native auth.json value.
// Unknown client settings are ignored, and no source file is read or changed.
func ImportNativeCredentials(raw []byte, now time.Time) (*Credentials, error) {
	if len(raw) > maxResponseBytes {
		return nil, ErrTokenResponse
	}
	var data map[string]json.RawMessage
	if json.Unmarshal(raw, &data) != nil || data == nil {
		return nil, ErrTokenResponse
	}
	envelope, err := json.Marshal(map[string]any{"code": 0, "data": data})
	if err != nil {
		return nil, ErrTokenResponse
	}
	return decodeCredentials(envelope, now)
}

// ValidateCredentials checks a candidate with the first-party account service.
// Decoding JWT claims alone never authenticates an imported session.
func ValidateCredentials(ctx context.Context, client *http.Client, candidate Credentials) error {
	parsed, err := ParseCredentials(candidate.AccessToken, candidate.RefreshToken, time.Now())
	if err != nil {
		return err
	}
	if parsed.IAM {
		return validateIAMSession(ctx, client, parsed.AccessToken)
	}
	_, err = accountRequest(ctx, client, http.MethodGet, "/api/web/auth/v1/user_info", parsed.AccessToken, nil)
	return err
}
