// Package raccoonoauth implements the observed Raccoon 1.2.9 desktop
// authorization-code exchange. It never synthesizes device attestations or
// captcha results, and it does not register or intercept the desktop URL scheme.
package raccoonoauth

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
)

const (
	desktopOrigin    = "https://xiaohuanxiong.com"
	exchangeURL      = desktopOrigin + "/api/web/auth/v1/login_with_authorization_code"
	issuer           = "xiaohuanxiong.com/iam"
	maxCodeBytes     = 4096
	maxResponseBytes = 1024 * 1024
)

var (
	ErrCallback       = errors.New("invalid Raccoon desktop authorization callback")
	ErrCode           = errors.New("invalid Raccoon authorization code")
	ErrCodeExpired    = errors.New("raccoon authorization code expired or already used; sign in again")
	ErrExchange       = errors.New("raccoon authorization exchange failed")
	ErrTokenResponse  = errors.New("invalid Raccoon token response")
	ErrClientRequired = errors.New("an HTTP client with the intended proxy policy is required")
)

// DesktopLoginURL reproduces the public native login link, not a generic
// client_id/PKCE flow. Normal browser sign-in and provider challenges still run.
// The native callback belongs to the installed app. Opening this URL alone does
// not connect a web gateway or give it ownership of that callback.
func DesktopLoginURL() string {
	q := url.Values{"login_source": {"desktop"}, "appname": {"商汤小浣熊客户端"}}
	return desktopOrigin + "/authorize?" + q.Encode()
}

func validCode(code string) bool {
	return code != "" && len(code) <= maxCodeBytes && strings.TrimSpace(code) == code &&
		strings.IndexFunc(code, unicode.IsControl) < 0
}

// ParseDesktopCallback only parses an explicitly supplied callback. A future
// UI must bind manual submission to the authenticated administrator's session;
// the native callback has no state parameter to authenticate a web login.
// Do not change OS protocol registration or swallow callbacks from the app.
func ParseDesktopCallback(raw string) (string, error) {
	if len(raw) > 16384 || strings.ContainsAny(raw, "#\r\n\t") {
		return "", ErrCallback
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "office-raccoon" || u.Host != "auth" || u.User != nil || u.Opaque != "" || u.EscapedPath() != "/callback" {
		return "", ErrCallback
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(q) != 1 || len(q["code"]) != 1 || !validCode(q.Get("code")) {
		return "", ErrCallback
	}
	return q.Get("code"), nil
}

// Credentials is server-side only: do not put it directly in HTTP responses or
// logs. IAM tokens do not have a refresh token. Legacy pairs may have one.
// IAM's signature and actual account permissions remain verified upstream;
// reading JWT claims here is only a format/expiry check on an HTTPS response.
type Credentials struct {
	AccessToken    string    `json:"-"`
	RefreshToken   string    `json:"-"`
	ExpiresAt      time.Time `json:"expires_at,omitempty"`
	IAM            bool      `json:"iam"`
	OfficeIdentity string    `json:"office_identity,omitempty"`
	OfficeOrgName  string    `json:"office_org_name,omitempty"`
	OfficeOrgRole  string    `json:"office_org_role,omitempty"`
}

func (c Credentials) String() string   { return "RaccoonCredentials{redacted}" }
func (c Credentials) GoString() string { return c.String() }

func decodeCredentials(raw []byte, now time.Time) (*Credentials, error) {
	var envelope struct {
		Code *int `json:"code"`
		Data struct {
			AccessToken    string `json:"access_token"`
			RefreshToken   string `json:"refresh_token"`
			OfficeIdentity string `json:"office_identity"`
			OfficeOrgName  string `json:"office_org_name"`
			OfficeOrgRole  string `json:"office_org_role"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &envelope) != nil || envelope.Code == nil {
		return nil, ErrTokenResponse
	}
	if *envelope.Code == 200035 {
		return nil, ErrCodeExpired
	}
	if *envelope.Code != 0 {
		return nil, ErrExchange
	}
	token, refresh := envelope.Data.AccessToken, envelope.Data.RefreshToken
	validToken := func(s string) bool {
		return s != "" && len(s) <= 65536 && strings.IndexFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) < 0
	}
	if !validToken(token) {
		return nil, ErrTokenResponse
	}
	out := &Credentials{AccessToken: token, RefreshToken: refresh}
	for _, field := range []struct {
		value  string
		target *string
	}{
		{envelope.Data.OfficeIdentity, &out.OfficeIdentity},
		{envelope.Data.OfficeOrgName, &out.OfficeOrgName},
		{envelope.Data.OfficeOrgRole, &out.OfficeOrgRole},
	} {
		if len(field.value) > 1024 || strings.IndexFunc(field.value, unicode.IsControl) >= 0 {
			return nil, ErrTokenResponse
		}
		*field.target = strings.TrimSpace(field.value)
	}
	parts := strings.Split(token, ".")
	if len(parts) == 3 {
		claimsRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
		var claims struct {
			Iss string          `json:"iss"`
			Sub json.RawMessage `json:"sub"`
			Exp json.RawMessage `json:"exp"`
		}
		if err == nil && json.Unmarshal(claimsRaw, &claims) == nil {
			var exp int64
			expOK := len(claims.Exp) > 0 && json.Unmarshal(claims.Exp, &exp) == nil && exp > 0 && exp <= 253402300799
			if strings.HasSuffix(claims.Iss, "/iam") {
				var sub string
				if !expOK || claims.Iss != issuer || json.Unmarshal(claims.Sub, &sub) != nil || strings.TrimSpace(sub) == "" || exp <= now.Unix() {
					return nil, ErrTokenResponse
				}
				out.IAM = true
				out.RefreshToken = "" // never retain a stale legacy grant after migration
				out.ExpiresAt = time.Unix(exp, 0).UTC()
				return out, nil
			}
			if expOK {
				out.ExpiresAt = time.Unix(exp, 0).UTC()
			}
		}
	}
	if !validToken(refresh) {
		return nil, ErrTokenResponse
	}
	return out, nil
}

// ExchangeDesktopCode exchanges a fresh, legitimately obtained, single-use code.
// The caller supplies a client using its normal proxy transport. No HAR tokens,
// cookies, captcha results, fake hardware IDs or custom fingerprint are injected.
// Redirects are refused: the code must never be sent to an alternate origin.
// There are no retries because a one-time code may have been consumed upstream.
func ExchangeDesktopCode(ctx context.Context, client *http.Client, code string) (*Credentials, error) {
	if client == nil {
		return nil, ErrClientRequired
	}
	if !validCode(code) {
		return nil, ErrCode
	}
	body, err := json.Marshal(struct {
		Code string `json:"authorization_code"`
	}{code})
	if err != nil {
		return nil, ErrCode
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, exchangeURL, bytes.NewReader(body))
	if err != nil {
		return nil, ErrExchange
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	safeClient := *client
	safeClient.Jar = nil
	safeClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if safeClient.Timeout <= 0 || safeClient.Timeout > 15*time.Second {
		safeClient.Timeout = 15 * time.Second
	}
	resp, err := safeClient.Do(req)
	if err != nil {
		return nil, ErrExchange
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, ErrExchange
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || len(raw) > maxResponseBytes {
		return nil, ErrTokenResponse
	}
	return decodeCredentials(raw, time.Now())
}
