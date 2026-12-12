package service

import (
	"context"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

type raccoonInitialContentKey struct{}

func isRaccoonInitialContentAffinity(ctx context.Context, hash string) bool {
	return hash != "" && ctx.Value(raccoonInitialContentKey{}) == hash
}

// Header-based sessions have already returned from GenerateSessionHash. Scope
// both Redis keys, including the compatibility read, without using bearer data.
func scopeRaccoonContentAffinity(c *gin.Context, body []byte, current, legacy string) (string, string) {
	key := getAPIKeyFromContext(c)
	if key == nil || key.ID <= 0 || c.Request == nil {
		return current, legacy
	}
	ctx := c.Request.Context()
	platform, resolved := ResolvedTargetPlatformFromContext(ctx)
	if !resolved && key.Group != nil {
		platform = key.Group.Platform
	}
	if platform != PlatformRaccoon {
		return current, legacy
	}
	root := openAIRequestPayloadView(body)
	if strings.TrimSpace(root.Get("prompt_cache_key").String()) != "" {
		return current, legacy
	}
	current, legacy = deriveOpenAISessionHashes("raccoon:content:" + strconv.FormatInt(key.ID, 10) + ":" + legacy)
	if raccoonInitialPrompt(c, root) {
		c.Request = c.Request.WithContext(context.WithValue(ctx, raccoonInitialContentKey{}, current))
	}
	return current, legacy
}

func raccoonInitialPrompt(c *gin.Context, root gjson.Result) bool {
	if raccoonHeaderIdentifier(c.Request.Header, raccoonSessionIDHeader, "Ah-Thread-Id", "X-Claude-Code-Session-Id") != "" ||
		raccoonCodexMetadataIdentifier(c.Request.Header, "session_id") != "" {
		return false
	}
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
