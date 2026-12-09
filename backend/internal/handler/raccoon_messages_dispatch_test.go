package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestRaccoonMessagesDispatchGate(t *testing.T) {
	cases := []struct {
		name, group, target string
		candidates          []string
		allow, want         bool
	}{
		{name: "native", group: service.PlatformRaccoon, want: true},
		{name: "grok_unchanged", group: service.PlatformGrok, want: true},
		{name: "openai_disabled", group: service.PlatformOpenAI, want: false},
		{name: "openai_enabled", group: service.PlatformOpenAI, allow: true, want: true},
		{name: "composite_native_target", group: service.PlatformComposite, target: service.PlatformRaccoon, want: true},
		{name: "composite_native_pool", group: service.PlatformComposite, candidates: []string{service.PlatformRaccoon}, want: true},
		{name: "composite_exempt_pool", group: service.PlatformComposite, candidates: []string{service.PlatformRaccoon, service.PlatformGrok}, want: true},
		{name: "composite_mixed_requires_permission", group: service.PlatformComposite, candidates: []string{service.PlatformRaccoon, service.PlatformOpenAI}, want: false},
		{name: "composite_mixed_authorized", group: service.PlatformComposite, candidates: []string{service.PlatformRaccoon, service.PlatformOpenAI}, allow: true, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			if tc.target != "" {
				ctx = service.WithResolvedTargetPlatform(ctx, tc.target)
			}
			if tc.candidates != nil {
				ctx = service.WithCompositeCandidatePlatforms(ctx, tc.candidates)
			}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil).WithContext(ctx)
			key := &service.APIKey{Group: &service.Group{Platform: tc.group, AllowMessagesDispatch: tc.allow}}
			require.Equal(t, tc.want, allowOpenAICompatibleMessagesDispatch(c, key))
		})
	}
}

func TestRaccoonMessagesDispatchReachesGateway(t *testing.T) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"sn-deepseek-v4-1-flash-1017","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	id := int64(8)
	c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 1, GroupID: &id, User: &service.User{ID: 1}, Group: &service.Group{ID: id, Platform: service.PlatformRaccoon}})
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 1, Concurrency: 1})
	(&OpenAIGatewayHandler{}).Messages(c)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.NotContains(t, rec.Body.String(), "does not allow /v1/messages dispatch")
}
