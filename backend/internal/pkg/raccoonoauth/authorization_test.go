package raccoonoauth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
	"time"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (fn roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }
func reply(status int, text string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(text))}
}
func envelope(code int, token, refresh string) string {
	b, _ := json.Marshal(map[string]any{"code": code, "data": map[string]string{"access_token": token, "refresh_token": refresh}})
	return string(b)
}
func syntheticIAM(iss string, expiry int64) string {
	p, _ := json.Marshal(map[string]any{"iss": iss, "sub": "synthetic-user", "exp": expiry})
	return "fixture." + base64.RawURLEncoding.EncodeToString(p) + ".not-a-real-signature"
}

func TestDesktopLoginURLMatchesCapture(t *testing.T) {
	u, err := url.Parse(DesktopLoginURL())
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Scheme != "https" || u.Host != "xiaohuanxiong.com" || u.Path != "/authorize" || len(q) != 2 || q.Get("login_source") != "desktop" || q.Get("appname") != "商汤小浣熊客户端" {
		t.Fatal("incorrect desktop login contract")
	}
	for _, name := range []string{"client_id", "code_challenge", "redirect_uri", "state", "device_id", "fingerprint"} {
		if q.Has(name) {
			t.Fatalf("invented native login parameter %s", name)
		}
	}
	t.Log("native authorize link; two observed parameters; no fabricated PKCE/client/device fields")
}
func TestDesktopCallback(t *testing.T) {
	good := "office-raccoon://auth/callback?code=offline-code%2Bvalue"
	code, err := ParseDesktopCallback(good)
	if err != nil || code != "offline-code+value" {
		t.Fatal("failed to parse native callback")
	}
	for _, bad := range []string{"", "https://auth/callback?code=x", "office-raccoon://user@auth/callback?code=x", "office-raccoon://auth:80/callback?code=x", "office-raccoon://other/callback?code=x", "office-raccoon://auth/other?code=x", "office-raccoon://auth/callback?code=", good + "&code=duplicate", good + "&access_token=secret", good + "#", good + "&state=unobserved", "office-raccoon://auth/callback?code=foo%0abar", "office-raccoon://auth/callback?code=%ZZ", "office-raccoon://auth/callback?code=" + strings.Repeat("a", maxCodeBytes+1)} {
		if _, err := ParseDesktopCallback(bad); !errors.Is(err, ErrCallback) {
			t.Fatal("invalid callback accepted")
		}
	}
}
func TestExchangeWireContractAndClientIsolation(t *testing.T) {
	calls := 0
	jar, _ := cookiejar.New(nil)
	u, _ := url.Parse(desktopOrigin)
	jar.SetCookies(u, []*http.Cookie{{Name: "session", Value: "synthetic"}})
	client := &http.Client{Jar: jar, Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != "POST" || r.URL.String() != exchangeURL || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" || r.Header.Get("X-Device-ID") != "" {
			t.Fatal("unexpected exchange endpoint/headers")
		}
		var payload map[string]string
		if json.NewDecoder(r.Body).Decode(&payload) != nil || len(payload) != 1 || payload["authorization_code"] != "synthetic-once" {
			t.Fatal("unexpected exchange fields")
		}
		return reply(200, envelope(0, "synthetic-legacy", "synthetic-refresh")), nil
	})}
	got, err := ExchangeDesktopCode(context.Background(), client, "synthetic-once")
	if err != nil || got.AccessToken != "synthetic-legacy" || got.RefreshToken != "synthetic-refresh" || got.IAM {
		t.Fatal("legacy exchange failed")
	}
	if calls != 1 || client.Timeout != 0 || client.Jar != jar || client.CheckRedirect != nil {
		t.Fatal("caller client modified or request retried")
	}
	encoded, _ := json.Marshal(got)
	if strings.Contains(string(encoded), "synthetic") || strings.Contains(fmt.Sprintf("%+v %#v", got, got), "synthetic") {
		t.Fatal("credentials leaked through formatting")
	}
	t.Log("one POST through caller transport; no cookies or forged fields; sensitive values redacted")
}
func TestIAMAccessOnlyAndExpiry(t *testing.T) {
	now := time.Unix(1900000000, 0)
	token := syntheticIAM(issuer, now.Unix()+300)
	got, err := decodeCredentials([]byte(envelope(0, token, "discard-refresh-for-iam")), now)
	if err != nil || !got.IAM || got.RefreshToken != "" || got.ExpiresAt.Unix() != now.Unix()+300 {
		t.Fatal("IAM format not recognized")
	}
	for _, token := range []string{syntheticIAM(issuer, now.Unix()-1), syntheticIAM("other.invalid/iam", now.Unix()+300), "missing-refresh-legacy", "bad token"} {
		if _, err := decodeCredentials([]byte(envelope(0, token, "")), now); !errors.Is(err, ErrTokenResponse) {
			t.Fatal("invalid token response accepted")
		}
	}
}
func TestExchangeErrorsNeverExposeCredentials(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		want       error
	}{
		{"expired", envelope(200035, "private-value", ""), 200, ErrCodeExpired},
		{"business_failure", envelope(42, "private-value", ""), 200, ErrExchange},
		{"missing_code", `{"data":{"access_token":"private-value"}}`, 200, ErrTokenResponse},
		{"malformed", "private-value", 200, ErrTokenResponse},
		{"too_large", strings.Repeat("x", maxResponseBytes+1), 200, ErrTokenResponse},
		{"unauthorized", "private-value", 401, ErrExchange},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) { return reply(tc.status, tc.body), nil })}
			_, err := ExchangeDesktopCode(context.Background(), client, "synthetic-once")
			if !errors.Is(err, tc.want) || strings.Contains(err.Error(), "private-value") {
				t.Fatal("unsafe or incorrect exchange failure")
			}
		})
	}
	client := &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("transport error including private-value")
	})}
	if _, err := ExchangeDesktopCode(context.Background(), client, "synthetic-once"); err != ErrExchange {
		t.Fatal("transport error leaked")
	}
}
func TestExchangeRefusesRedirectAndBadInputs(t *testing.T) {
	calls := 0
	client := &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		calls++
		r := reply(307, "")
		r.Header.Set("Location", "https://other.invalid/steal")
		return r, nil
	})}
	if _, err := ExchangeDesktopCode(context.Background(), client, "synthetic-once"); err != ErrExchange || calls != 1 {
		t.Fatal("redirect followed")
	}
	for _, code := range []string{"", " spaces ", "line\nfeed", strings.Repeat("x", maxCodeBytes+1)} {
		if _, err := ExchangeDesktopCode(context.Background(), client, code); err != ErrCode {
			t.Fatal("invalid code accepted")
		}
	}
	if _, err := ExchangeDesktopCode(context.Background(), nil, "synthetic-once"); err != ErrClientRequired {
		t.Fatal("client must be explicit")
	}
	if calls != 1 {
		t.Fatal("invalid input sent upstream")
	}
}
