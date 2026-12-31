package raccoonoauth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func legacyJWT(exp int64) string {
	raw, _ := json.Marshal(map[string]any{"exp": exp, "sub": 123, "iss": "legacy"})
	return "fixture." + base64.RawURLEncoding.EncodeToString(raw) + ".synthetic"
}
func TestLifecycleNativeExpiryBoundaries(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	for _, delta := range []int64{301, 300, 299, 1, 0, -1} {
		legacy, err := ParseCredentials(legacyJWT(now.Unix()+delta), "refresh", now)
		if err != nil || legacy.NeedsRefresh(now) != (delta <= 300) {
			t.Fatalf("legacy boundary %d: %v", delta, err)
		}
		iam, err := ParseCredentials(syntheticIAM(issuer, now.Unix()+delta), "stale", now)
		if delta <= 0 {
			if !errors.Is(err, ErrTokenResponse) {
				t.Fatal("expired IAM accepted")
			}
			continue
		}
		if err != nil || iam.NeedsRefresh(now) || iam.RefreshToken != "" {
			t.Fatal("IAM boundary invalid")
		}
	}
	opaque, err := ParseCredentials("opaque", "refresh", now)
	if err != nil || !opaque.NeedsRefresh(now) {
		t.Fatal("unknown expiry must not be treated as fresh")
	}
	for _, claims := range []string{
		`{"iss":"xiaohuanxiong.com/iam","sub":123,"exp":9999999999}`,
		`{"iss":"xiaohuanxiong.com/iam","sub":"x","exp":"9999999999"}`,
		`{"iss":"evil.invalid/iam","sub":"x","exp":9999999999}`,
	} {
		_, err := ParseCredentials("fixture."+base64.RawURLEncoding.EncodeToString([]byte(claims))+".x", "stale", now)
		if !errors.Is(err, ErrTokenResponse) {
			t.Fatal("invalid IAM downgraded to legacy")
		}
	}
}
func TestLifecycleRefreshWireAndRotation(t *testing.T) {
	for _, refresh := range []string{"rotated", "omit"} {
		t.Run(refresh, func(t *testing.T) {
			old := Credentials{AccessToken: legacyJWT(time.Now().Unix() + 10), RefreshToken: "old-refresh"}
			nextToken := legacyJWT(time.Now().Unix() + 3600)
			jar, _ := cookiejar.New(nil)
			u, _ := url.Parse(desktopOrigin)
			jar.SetCookies(u, []*http.Cookie{{Name: "private", Value: "must-not-send"}})
			count := 0
			client := &http.Client{Jar: jar, Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				count++
				if r.URL.String() != desktopOrigin+"/api/web/auth/v1/refresh" || r.Method != "POST" || r.Header.Get("Authorization") != "Bearer "+old.AccessToken || r.Header.Get("Cookie") != "" {
					t.Fatal("incorrect refresh contract")
				}
				var body map[string]string
				if json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 1 || body["refresh_token"] != old.RefreshToken {
					t.Fatal("incorrect refresh body")
				}
				data := map[string]string{"access_token": nextToken}
				if refresh != "omit" {
					data["refresh_token"] = refresh
				}
				raw, _ := json.Marshal(map[string]any{"code": 0, "data": data})
				return reply(200, string(raw)), nil
			})}
			got, err := RefreshCredentials(context.Background(), client, old)
			expected := refresh
			if refresh == "omit" {
				expected = old.RefreshToken
			}
			if err != nil || got.RefreshToken != expected || got.AccessToken != nextToken || count != 1 || got.NeedsRefresh(time.Now()) {
				t.Fatal("refresh rotation invalid", err)
			}
		})
	}
}

func TestLifecycle403CloudflareBlockIsMarked(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want bool
	}{
		{"cloudflare1010", `{"cloudflare_error":true,"code":1010}`, true},
		{"plain403", `{"message":"forbidden"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := Credentials{AccessToken: legacyJWT(time.Now().Unix() + 10), RefreshToken: "old-refresh"}
			client := &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
				return reply(http.StatusForbidden, tc.body), nil
			})}
			_, err := RefreshCredentials(context.Background(), client, old)
			var statusErr *StatusError
			if !errors.As(err, &statusErr) || statusErr.Status != http.StatusForbidden || statusErr.ClientBlocked != tc.want {
				t.Fatalf("unexpected status error: %#v err=%v", statusErr, err)
			}
			if strings.Contains(err.Error(), "cloudflare") || strings.Contains(err.Error(), "message") {
				t.Fatalf("status error leaked body: %v", err)
			}
		})
	}
}
func TestLifecycleIAMNeverLegacyRefresh(t *testing.T) {
	count := 0
	client := &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) { count++; return nil, errors.New("must-not-call") })}
	c := Credentials{AccessToken: syntheticIAM(issuer, time.Now().Unix()+3600), RefreshToken: "stale"}
	if _, err := RefreshCredentials(context.Background(), client, c); !errors.Is(err, ErrLoginRequired) || count != 0 {
		t.Fatal("IAM used legacy grant")
	}
	s, err := NewSession(client, c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.AccessToken(context.Background(), c.AccessToken); !errors.Is(err, ErrLoginRequired) || count != 0 {
		t.Fatal("IAM rejection retried")
	}
}
func TestLifecycleIAMMigrationAndConfirm(t *testing.T) {
	access := syntheticIAM(issuer, time.Now().Unix()+3600)
	var paths []string
	userInfo := 0
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.URL.Path)
		switch r.URL.Path {
		case "/api/web/auth/v1/refresh":
			return reply(200, envelope(0, access, "stale")), nil
		case "/api/web/auth/v1/user_info":
			userInfo++
			if userInfo == 1 {
				return reply(200, `{"code":200901}`), nil
			}
			return reply(200, `{"code":0,"data":{"id":"synthetic"}}`), nil
		case "/api/web/auth/v1/iam/confirm":
			if r.Method != "POST" {
				t.Fatal("invalid confirm method")
			}
			return reply(200, `{"code":0}`), nil
		}
		t.Fatal("unexpected endpoint")
		return nil, nil
	})}
	c, err := RefreshCredentials(context.Background(), client, Credentials{AccessToken: "legacy", RefreshToken: "refresh"})
	if err != nil || !c.IAM || c.RefreshToken != "" || len(paths) != 4 || userInfo != 2 {
		t.Fatal("migration/confirmation invalid", err)
	}
}
func TestLifecycleRefreshFailuresRedacted(t *testing.T) {
	old := Credentials{AccessToken: "legacy", RefreshToken: "refresh"}
	for _, status := range []int{401, 403, 429, 500, 302} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			calls := 0
			client := &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
				calls++
				res := reply(status, `{"message":"private-token-secret"}`)
				res.Header.Set("Location", "https://evil.invalid")
				res.Header.Set("Retry-After", "60")
				return res, nil
			})}
			_, err := RefreshCredentials(context.Background(), client, old)
			if err == nil || calls != 1 || strings.Contains(err.Error(), "secret") {
				t.Fatal("unsafe failure handling")
			}
			if status == 401 && !errors.Is(err, ErrLoginRequired) {
				t.Fatal("401 not requiring login")
			}
			if status == 429 {
				var e *StatusError
				if !errors.As(err, &e) || e.RetryAfter != time.Minute {
					t.Fatal("retry delay lost")
				}
			}
		})
	}
	for _, body := range []string{`{`, strings.Repeat("x", maxResponseBytes+1), `{"code":200003}`, `{"code":200009}`, `{"code":0,"data":{"access_token":"x","refresh_token":""}}`} {
		client := &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) { return reply(200, body), nil })}
		if _, err := RefreshCredentials(context.Background(), client, old); err == nil {
			t.Fatal("invalid response accepted")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) { return nil, r.Context().Err() })}
	if _, err := RefreshCredentials(ctx, client, old); !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled request lost", err)
	}
}
func TestLifecycleConcurrentRefreshAndWaiterCancellation(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	now := time.Now()
	next := legacyJWT(now.Unix() + 3600)
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		return reply(200, envelope(0, next, "rotated")), nil
	})}
	s, err := NewSession(client, Credentials{AccessToken: legacyJWT(now.Unix() + 5), RefreshToken: "refresh"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { _, err := s.AccessToken(ctx, ""); first <- err }()
	<-started
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatal("waiter cancellation failed")
	}
	var wg sync.WaitGroup
	errs := make(chan error, 24)
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			token, err := s.AccessToken(context.Background(), "")
			if err == nil && token != next {
				err = errors.New("wrong token")
			}
			errs <- err
		}()
	}
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("refresh stampede: %d", calls.Load())
	}
}
func TestLifecycleOwnershipAndRetryCooldown(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	client := &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		close(started)
		<-release
		return reply(200, envelope(0, legacyJWT(time.Now().Unix()+3600), "rotated")), nil
	})}
	s, err := NewSession(client, Credentials{AccessToken: "old", RefreshToken: "refresh"})
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { _, err := s.AccessToken(context.Background(), ""); result <- err }()
	<-started
	replacement := Credentials{AccessToken: syntheticIAM(issuer, time.Now().Unix()+7200)}
	if s.Replace(replacement) != nil {
		t.Fatal("replacement failed")
	}
	close(release)
	if err := <-result; !errors.Is(err, ErrSessionChanged) {
		t.Fatal("old result not discarded", err)
	}
	if s.Credentials().AccessToken != replacement.AccessToken {
		t.Fatal("old refresh overwrote new account")
	}
	var calls atomic.Int32
	throttled := &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		r := reply(429, "private")
		r.Header.Set("Retry-After", "60")
		return r, nil
	})}
	s, _ = NewSession(throttled, Credentials{AccessToken: "old", RefreshToken: "refresh"})
	for i := 0; i < 12; i++ {
		if _, err := s.AccessToken(context.Background(), ""); err == nil {
			t.Fatal("429 accepted")
		}
	}
	if calls.Load() != 1 || s.Credentials().AccessToken != "old" {
		t.Fatal("rate limit retried or credential changed")
	}
}
func TestLifecycleResponseReadError(t *testing.T) {
	client := &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(errorReader{})}, nil
	})}
	if _, err := RefreshCredentials(context.Background(), client, Credentials{AccessToken: "old", RefreshToken: "refresh"}); !errors.Is(err, ErrTokenResponse) {
		t.Fatal(err)
	}
}

type errorReader struct{}

func (errorReader) Read([]byte) (int, error) { return 0, errors.New("private upstream error") }

func TestMigrationReturnsIrreversibleRotationOnValidationFailure(t *testing.T) {
	token := syntheticIAM(issuer, time.Now().Unix()+3600)
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/api/web/auth/v1/refresh" {
			return reply(200, envelope(0, token, "stale")), nil
		}
		return reply(503, `{"private":"not exposed"}`), nil
	})}
	next, err := RefreshCredentials(context.Background(), client, Credentials{AccessToken: "legacy", RefreshToken: "old"})
	if err == nil || next == nil || !next.IAM || next.AccessToken != token || next.RefreshToken != "" {
		t.Fatal("must retain new IAM token without reusing consumed refresh", err)
	}
	if strings.Contains(err.Error(), "private") {
		t.Fatal("error leaked response body")
	}
}

func TestAccountRequestDistinguishesRestrictionFromRateLimit(t *testing.T) {
	for _, restricted := range []bool{true, false} {
		calls := 0
		client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			calls++
			body := `{"error":{"code":200001,"message":"synthetic-private-token"}}`
			if restricted {
				body = `{"error":{"code":200109,"message":"synthetic-private-token"}}`
			}
			return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": []string{"60"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
		_, err := accountRequest(context.Background(), client, http.MethodGet, "/api/web/auth/v1/user_info", "synthetic", nil)
		if restricted {
			if !errors.Is(err, ErrAccountRestricted) {
				t.Fatalf("restriction classified as %v", err)
			}
		} else {
			var status *StatusError
			if !errors.As(err, &status) || status.RetryAfter != time.Minute {
				t.Fatalf("rate limit classified as %v", err)
			}
		}
		if calls != 1 || strings.Contains(err.Error(), "synthetic-private-token") {
			t.Fatal("retried or leaked upstream diagnostic")
		}
	}
}
