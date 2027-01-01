package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/raccoonoauth"
	"github.com/gin-gonic/gin"
)

const (
	RaccoonBaseURL      = "https://xiaohuanxiong.com/api/web/llm/v2"
	RaccoonChatURL      = RaccoonBaseURL + "/chat/completions"
	RaccoonDefaultModel = "sn-deepseek-v4-1-flash-1017"
)

func (a *Account) IsRaccoon() bool { return a != nil && a.Platform == PlatformRaccoon }

func normalizeRaccoonCredentials(values map[string]any, now time.Time) (map[string]any, error) {
	raw, err := json.Marshal(values)
	if err != nil {
		return nil, raccoonoauth.ErrTokenResponse
	}
	credentials, err := raccoonoauth.ImportNativeCredentials(raw, now)
	if err != nil {
		return nil, err
	}
	out := shallowCopyMap(values)
	out["access_token"] = credentials.AccessToken
	delete(out, "api_key")
	delete(out, "base_url")
	delete(out, "api_base_urls")
	delete(out, "refresh_token")
	if credentials.RefreshToken != "" {
		out["refresh_token"] = credentials.RefreshToken
	}
	delete(out, "expires_at")
	if !credentials.ExpiresAt.IsZero() {
		out["expires_at"] = credentials.ExpiresAt.Format(time.RFC3339)
	}
	out["auth_mode"] = "native_desktop"
	out["office_identity"] = credentials.OfficeIdentity
	out["office_org_name"] = credentials.OfficeOrgName
	out["office_org_role"] = credentials.OfficeOrgRole
	return out, nil
}

func applyRaccoonHeaders(req *http.Request, account *Account) error {
	if req.URL.Scheme != "https" || req.URL.Host != "xiaohuanxiong.com" || req.URL.User != nil {
		return errors.New("raccoon credential origin mismatch")
	}
	req.Header.Del("Cookie")
	req.Header.Del("X-Api-Key")
	req.Header.Del("X-Org-Code")
	identity := strings.TrimSpace(account.GetCredential("office_identity"))
	if strings.ContainsAny(identity, "\r\n\x00") || len(identity) > 1024 {
		return raccoonoauth.ErrTokenResponse
	}
	if identity != "" && identity != "personal" {
		req.Header.Set("X-Org-Code", identity)
	}
	return nil
}

type raccoonAccountTransport struct {
	upstream HTTPUpstream
	account  *Account
}

func (t raccoonAccountTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.upstream == nil || t.account == nil {
		return nil, errors.New("raccoon HTTP transport unavailable")
	}
	if req.URL.Host != "xiaohuanxiong.com" || req.URL.Scheme != "https" || req.URL.User != nil {
		return nil, errors.New("raccoon credential origin mismatch")
	}
	proxy := ""
	if t.account.ProxyID != nil {
		if t.account.Proxy == nil {
			return nil, errors.New("configured Raccoon proxy unavailable")
		}
		proxy = t.account.Proxy.URL()
	}
	clone := req.Clone(WithHTTPUpstreamRedirectsDisabled(req.Context()))
	return t.upstream.Do(clone, proxy, t.account.ID, t.account.Concurrency)
}

type RaccoonTokenRefresher struct {
	upstream HTTPUpstream
	rejected string
	gateway  *OpenAIGatewayService
}

func (r *RaccoonTokenRefresher) CacheKey(a *Account) string {
	return fmt.Sprintf("raccoon:oauth:%d", a.ID)
}
func (r *RaccoonTokenRefresher) CanRefresh(a *Account) bool {
	if !a.IsRaccoon() || a.Type != AccountTypeOAuth || a.IsRateLimited() || (raccoonValidationPending(a) && !a.Schedulable) {
		return false
	}
	c, err := raccoonoauth.ParseCredentials(a.GetCredential("access_token"), a.GetCredential("refresh_token"), time.Unix(0, 0))
	return err == nil && ((!c.IAM && c.RefreshToken != "") || raccoonValidationPending(a))
}
func (r *RaccoonTokenRefresher) NeedsRefresh(a *Account, _ time.Duration) bool {
	c, err := raccoonoauth.ParseCredentials(a.GetCredential("access_token"), a.GetCredential("refresh_token"), time.Unix(0, 0))
	return err != nil || raccoonValidationPending(a) || (r.rejected != "" && c.AccessToken == r.rejected) || c.NeedsRefresh(time.Now())
}
func (r *RaccoonTokenRefresher) Refresh(ctx context.Context, a *Account) (map[string]any, error) {
	raw, err := json.Marshal(a.Credentials)
	if err != nil {
		return nil, raccoonoauth.ErrTokenResponse
	}
	c, err := raccoonoauth.ImportNativeCredentials(raw, time.Unix(0, 0))
	if err != nil {
		return nil, err
	}
	client := &http.Client{Transport: raccoonAccountTransport{r.upstream, a}}
	// A restricted legacy bearer may have expired during cooldown. In that
	// case use its normal refresh grant before validating the replacement.
	expiredLegacy := raccoonValidationPending(a) && !c.IAM && c.RefreshToken != "" && !c.ExpiresAt.IsZero() && !c.ExpiresAt.After(time.Now())
	if raccoonValidationPending(a) && !expiredLegacy {
		if err := raccoonoauth.ValidateCredentials(ctx, client, *c); err != nil {
			return nil, err
		}
		out := shallowCopyMap(a.Credentials)
		delete(out, "raccoon_validation_pending")
		delete(out, raccoonRestrictionKey)
		return out, nil
	}
	next, err := raccoonoauth.RefreshCredentials(ctx, client, *c)
	if next == nil {
		return nil, err
	}
	if expiredLegacy && err == nil && !next.IAM {
		err = raccoonoauth.ValidateCredentials(ctx, client, *next)
	}
	out := shallowCopyMap(a.Credentials)
	if err == nil {
		delete(out, raccoonRestrictionKey)
	}
	delete(out, "raccoon_validation_pending")
	if err != nil {
		out["raccoon_validation_pending"] = true
	}
	out["access_token"] = next.AccessToken
	delete(out, "refresh_token")
	if next.RefreshToken != "" {
		out["refresh_token"] = next.RefreshToken
	}
	delete(out, "expires_at")
	if !next.ExpiresAt.IsZero() {
		out["expires_at"] = next.ExpiresAt.Format(time.RFC3339)
	}
	return out, err
}

type RaccoonOAuthRefreshSuccessRepository interface {
	UpdateRaccoonOAuthCredentialsIfUnchanged(context.Context, int64, map[string]any, *int64, map[string]any) (bool, error)
}

func persistRaccoonRefreshCredentials(parent context.Context, repo AccountRepository, attempted *Account, credentials map[string]any) (*Account, bool, error) {
	cas, ok := repo.(RaccoonOAuthRefreshSuccessRepository)
	if !ok {
		return nil, false, errors.New("raccoon refresh CAS repository unavailable")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 10*time.Second)
	defer cancel()
	credentials["_token_version"] = time.Now().UnixMilli()
	applied, err := cas.UpdateRaccoonOAuthCredentialsIfUnchanged(ctx, attempted.ID, attempted.Credentials, attempted.ProxyID, credentials)
	if err != nil {
		return nil, false, &providerCycleContainmentRefreshError{err: errors.New("raccoon refresh credential persistence failed")}
	}
	current, err := repo.GetByID(ctx, attempted.ID)
	if err != nil || current == nil {
		return nil, applied, errors.New("raccoon durable account unavailable after refresh")
	}
	return current, applied, nil
}

func (s *OpenAIGatewayService) getRaccoonAccessToken(ctx context.Context, account *Account, rejected string) (string, error) {
	_, token, err := s.raccoonDispatchCredential(ctx, account, rejected)
	return token, err
}

// raccoonDispatchCredential returns the exact credential/proxy generation used
// on the wire, including after refresh. A later 200109 must not cool a newer login.
func (s *OpenAIGatewayService) raccoonDispatchCredential(ctx context.Context, account *Account, rejected string) (*Account, string, error) {
	if !account.IsRaccoon() || account.Type != AccountTypeOAuth {
		return nil, "", errors.New("raccoon requires OAuth credentials")
	}
	selected := snapshotOAuthRefreshAccount(account)
	current := account
	if s.accountRepo != nil {
		var err error
		current, err = s.currentSchedulingAccount(ctx, account)
		if err != nil || current == nil {
			return nil, "", errors.New("raccoon account unavailable")
		}
		if !current.IsRaccoon() || current.Type != AccountTypeOAuth || !current.IsActive() || !current.Schedulable {
			return nil, "", errors.New("raccoon account no longer schedulable")
		}
		if !raccoonSameSelection(selected, current) {
			return nil, "", errors.New("raccoon proxy changed; retry account selection")
		}
	}
	if current.IsRateLimited() {
		if raccoonRestrictionPending(current) {
			return nil, "", raccoonoauth.ErrAccountRestricted
		}
		return nil, "", raccoonoauth.ErrRateLimited
	}
	c, err := raccoonoauth.ParseCredentials(current.GetCredential("access_token"), current.GetCredential("refresh_token"), time.Unix(0, 0))
	if err != nil {
		return nil, "", raccoonoauth.ErrLoginRequired
	}
	pending := raccoonValidationPending(current)
	needs := pending || c.NeedsRefresh(time.Now()) || (rejected != "" && rejected == c.AccessToken)
	if !needs {
		return snapshotOAuthRefreshAccount(current), c.AccessToken, nil
	}
	if !pending && (c.IAM || c.RefreshToken == "") {
		return nil, "", raccoonoauth.ErrLoginRequired
	}
	if s.accountRepo == nil {
		return nil, "", errors.New("raccoon refresh repository unavailable")
	}
	if _, ok := s.accountRepo.(RaccoonOAuthRefreshSuccessRepository); !ok {
		return nil, "", errors.New("raccoon refresh CAS repository unavailable")
	}
	s.raccoonRefreshOnce.Do(func() {
		var cache GeminiTokenCache
		if s.openAITokenProvider != nil {
			cache = s.openAITokenProvider.tokenCache
		}
		s.raccoonRefreshAPI = NewOAuthRefreshAPI(s.accountRepo, cache)
	})
	// RefreshIfNeeded provides the existing local/distributed lock, reread and
	// double-check. Raccoon adds an exact-credential CAS + scheduler outbox save.
	result, err := s.raccoonRefreshAPI.RefreshIfNeeded(withOAuthRefreshRequestPath(ctx), current, &RaccoonTokenRefresher{upstream: s.httpUpstream, rejected: rejected, gateway: s}, 5*time.Minute)
	if err != nil {
		return nil, "", err
	}
	if result.LockHeld {
		return nil, "", errors.New("raccoon credentials are being refreshed")
	}
	if result.Account == nil || !result.Account.IsRaccoon() || result.Account.Type != AccountTypeOAuth || !result.Account.IsActive() || !result.Account.Schedulable {
		return nil, "", errors.New("raccoon account changed during refresh")
	}
	if raccoonRestrictionPending(result.Account) {
		return nil, "", raccoonoauth.ErrAccountRestricted
	}
	if result.Account.IsRateLimited() {
		return nil, "", raccoonoauth.ErrRateLimited
	}
	// A lost CAS can return a different, still unverified session.
	if raccoonValidationPending(result.Account) {
		return nil, "", raccoonoauth.ErrSessionChanged
	}
	if !raccoonSameSelection(selected, result.Account) {
		return nil, "", errors.New("raccoon proxy changed during refresh")
	}
	updated, err := raccoonoauth.ParseCredentials(result.Account.GetCredential("access_token"), result.Account.GetCredential("refresh_token"), time.Now())
	if err != nil {
		return nil, "", raccoonoauth.ErrLoginRequired
	}
	return snapshotOAuthRefreshAccount(result.Account), updated.AccessToken, nil
}

func (s *AccountTestService) testRaccoonAccountConnection(c *gin.Context, a *Account, model, prompt string) error {
	if s.openaiGatewayService == nil {
		return s.sendErrorAndEnd(c, "Raccoon gateway unavailable")
	}
	BeginRaccoonDispatchTiming(c, time.Now(), true)
	timing := raccoonTiming(c)
	defer timing.logProbe(c, a.ID)
	started := time.Now()
	attempt, token, err := s.openaiGatewayService.raccoonDispatchCredential(c.Request.Context(), a, "")
	timing.credential = time.Since(started)
	if err != nil {
		if raccoonStatusForbidden(err) {
			return s.sendErrorAndEnd(c, RaccoonForbiddenMessage)
		}
		return s.sendErrorAndEnd(c, err.Error())
	}
	if strings.TrimSpace(model) == "" {
		model = RaccoonDefaultModel
	}
	return s.testOpenAIChatCompletionsConnection(c, attempt, a.GetMappedModel(model), prompt, RaccoonBaseURL, token)
}

// PrepareRaccoonCredentials exchanges a native callback or validates an explicit
// credential import with the selected proxy. It never reads desktop files.
func (s *AccountTestService) PrepareRaccoonCredentials(ctx context.Context, raw []byte, callback string, proxy *Proxy) (map[string]any, error) {
	account := &Account{Platform: PlatformRaccoon, Type: AccountTypeOAuth, Concurrency: 1, Proxy: proxy}
	if proxy != nil {
		account.ProxyID = &proxy.ID
	}
	client := &http.Client{Transport: raccoonAccountTransport{s.httpUpstream, account}}
	var c *raccoonoauth.Credentials
	var err error
	if callback != "" {
		code := callback
		if strings.HasPrefix(callback, "office-raccoon:") {
			code, err = raccoonoauth.ParseDesktopCallback(callback)
			if err != nil {
				return nil, err
			}
		}
		c, err = raccoonoauth.ExchangeDesktopCode(ctx, client, code)
	} else {
		c, err = raccoonoauth.ImportNativeCredentials(raw, time.Now())
	}
	if err != nil {
		return nil, err
	}
	if err = raccoonoauth.ValidateCredentials(ctx, client, *c); err != nil {
		return nil, err
	}
	return normalizeRaccoonCredentials(map[string]any{"access_token": c.AccessToken, "refresh_token": c.RefreshToken, "office_identity": c.OfficeIdentity, "office_org_name": c.OfficeOrgName, "office_org_role": c.OfficeOrgRole}, time.Now())
}

// RefreshRaccoonAccount is also used by the existing admin Refresh button.
func (s *AccountTestService) RefreshRaccoonAccount(ctx context.Context, a *Account) (*Account, error) {
	if s.openaiGatewayService == nil {
		return nil, errors.New("raccoon gateway unavailable")
	}
	if _, err := s.openaiGatewayService.getRaccoonAccessToken(ctx, a, a.GetCredential("access_token")); err != nil {
		return nil, err
	}
	return s.accountRepo.GetByID(ctx, a.ID)
}

func raccoonValidationPending(a *Account) bool {
	pending, _ := a.Credentials["raccoon_validation_pending"].(bool)
	return pending || raccoonRestrictionPending(a)
}

const raccoonRestrictionKey = "raccoon_200109_pending"

func raccoonRestrictionPending(a *Account) bool {
	return a.IsRaccoon() && a.GetCredential(raccoonRestrictionKey) != ""
}

// Subject decoding is only a race guard, never authentication or signature verification.
func raccoonSubject(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		Subject string `json:"sub"`
	}
	if json.Unmarshal(raw, &claims) != nil {
		return ""
	}
	return claims.Subject
}
func raccoonSameSelection(selected, current *Account) bool {
	if !reflect.DeepEqual(selected.ProxyID, current.ProxyID) || selected.GetCredential("office_identity") != current.GetCredential("office_identity") {
		return false
	}
	before, after := selected.GetCredential("access_token"), current.GetCredential("access_token")
	if before == after {
		return true
	}
	sub := raccoonSubject(before)
	return sub != "" && sub == raccoonSubject(after)
}

func (s *OpenAIGatewayService) setRaccoonRefreshAPI(api *OAuthRefreshAPI) {
	s.raccoonRefreshOnce.Do(func() { s.raccoonRefreshAPI = api })
}

func (s *TokenRefreshService) registerRaccoon(gateway *OpenAIGatewayService) {
	for _, registration := range s.registrations {
		if registration.platform == PlatformRaccoon {
			return
		}
	}
	r := &RaccoonTokenRefresher{upstream: gateway.httpUpstream, gateway: gateway}
	s.registrations = append(s.registrations, tokenRefreshRegistration{platform: PlatformRaccoon, refresher: r, executor: r})
}

// RaccoonRestrictionMessage deliberately excludes the upstream body and tokens.
const RaccoonRestrictionMessage = "Raccoon upstream rate limited this account (200109); scheduling resumes only after cooldown and successful credential validation."

type RaccoonOAuthRestrictionRepository interface {
	SetRaccoonOAuthRestrictionIfUnchanged(context.Context, int64, map[string]any, *int64, time.Time) (bool, error)
}

type RaccoonOAuthRateLimitRepository interface {
	SetRaccoonOAuthRateLimitIfUnchanged(context.Context, int64, map[string]any, *int64, time.Time) (bool, error)
}

func (s *OpenAIGatewayService) cooldownRaccoonRestriction(ctx context.Context, attempted *Account, headers http.Header) (bool, error) {
	return s.cooldownRaccoon(ctx, attempted, headers, true)
}

func (s *OpenAIGatewayService) cooldownRaccoonRateLimit(ctx context.Context, attempted *Account, headers http.Header) (bool, error) {
	return s.cooldownRaccoon(ctx, attempted, headers, false)
}

func (s *OpenAIGatewayService) raccoonLimits() *RateLimitService {
	if s.rateLimitService != nil {
		return s.rateLimitService
	}
	return &RateLimitService{settingService: s.settingService}
}

func (s *RateLimitService) raccoonCooldownUntil(ctx context.Context, a *Account, headers http.Header, now time.Time) time.Time {
	if at := parseRetryAfterResetTime(headers, now); at != nil && at.After(now) {
		return *at
	}
	if wait, enabled := s.get429FallbackCooldown(ctx, a); enabled {
		return now.Add(wait)
	}
	return now
}

func (s *OpenAIGatewayService) cooldownRaccoon(ctx context.Context, attempted *Account, headers http.Header, verify bool) (bool, error) {
	stateCtx, cancel := openAIAccountStateContext(ctx)
	defer cancel()
	now := time.Now()
	limits := s.raccoonLimits()
	reset := limits.raccoonCooldownUntil(stateCtx, attempted, headers, now)
	if !verify && !reset.After(now) {
		return false, nil
	}
	var applied bool
	var err error
	if verify {
		repo, ok := s.accountRepo.(RaccoonOAuthRestrictionRepository)
		if !ok {
			return false, errors.New("raccoon restriction CAS repository unavailable")
		}
		applied, err = repo.SetRaccoonOAuthRestrictionIfUnchanged(stateCtx, attempted.ID, attempted.Credentials, attempted.ProxyID, reset)
	} else {
		repo, ok := s.accountRepo.(RaccoonOAuthRateLimitRepository)
		if !ok {
			return false, errors.New("raccoon rate limit CAS repository unavailable")
		}
		applied, err = repo.SetRaccoonOAuthRateLimitIfUnchanged(stateCtx, attempted.ID, attempted.Credentials, attempted.ProxyID, reset)
	}
	if applied {
		limits.notifyAccountSchedulingBlocked(attempted, reset, "raccoon_rate_limit")
	}
	return applied, err
}
