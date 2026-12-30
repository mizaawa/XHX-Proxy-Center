package service

import (
	"context"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

type raccoonInitialContentKey struct{}

func isRaccoonInitialContentAffinity(ctx context.Context, hash string) bool {
	return hash != "" && ctx.Value(raccoonInitialContentKey{}) == hash
}

type raccoonAffinityKey struct{}

// HasRaccoonAffinity protects the scoped routing key against generic Messages
// metadata fallbacks, which are intentionally unscoped for other platforms.
func HasRaccoonAffinity(c *gin.Context) bool {
	return c != nil && c.Request != nil && c.Request.Context().Value(raccoonAffinityKey{}) != nil
}

// ensureRaccoonAffinitySeed captures the tenant-scoped seed from the original
// client body before any protocol conversion or composite delegation. Direct
// handlers call GenerateSessionHash earlier; composite/delegated entry points
// bypass that hook, so their Raccoon account would otherwise hash the converted
// body and lose stable session affinity.
func ensureRaccoonAffinitySeed(c *gin.Context, account *Account, body []byte) {
	if c == nil || c.Request == nil || account == nil || !account.IsRaccoon() || len(body) == 0 {
		return
	}
	if c.Request.Context().Value(raccoonAffinityKey{}) != nil {
		return
	}
	keyID := int64(0)
	if key := getAPIKeyFromContext(c); key != nil {
		keyID = key.ID
	}
	seed, _ := raccoonAffinitySeed(c.Request.Header, body, keyID)
	if seed == "" {
		return
	}
	ctx := context.WithValue(c.Request.Context(), raccoonAffinityKey{}, seed)
	c.Request = c.Request.WithContext(ctx)
}

func raccoonRequestAffinity(c *gin.Context, body []byte) (string, bool) {
	key := getAPIKeyFromContext(c)
	if key == nil || key.ID <= 0 || c.Request == nil {
		return "", false
	}
	ctx := c.Request.Context()
	platform, resolved := ResolvedTargetPlatformFromContext(ctx)
	if !resolved && key.Group != nil {
		platform = key.Group.Platform
	}
	if platform != PlatformRaccoon {
		return "", false
	}
	seed, explicit := raccoonAffinitySeed(c.Request.Header, body, key.ID)
	if seed == "" {
		return "", true
	}
	current, legacy := deriveOpenAISessionHashes(seed)
	ctx = context.WithValue(ctx, raccoonAffinityKey{}, seed)
	if !explicit && raccoonInitialPrompt(openAIRequestPayloadView(body)) {
		ctx = context.WithValue(ctx, raccoonInitialContentKey{}, current)
	}
	c.Request = c.Request.WithContext(withOpenAILegacySessionHash(ctx, legacy))
	return current, true
}

func raccoonInitialPrompt(root gjson.Result) bool {
	for _, field := range []string{"session_id", "conversation_id", "conversation", "previous_response_id", "metadata.user_id", "metadata.session_id", "metadata.conversation_id"} {
		if root.Get(field).Exists() {
			return false
		}
	}
	items := root.Get("messages")
	if !items.Exists() {
		items = root.Get("input")
		if items.Type == gjson.String {
			return items.Str != ""
		}
	}
	return items.IsArray() && items.Get("0.role").Str == "user" && !items.Get("1").Exists()
}
