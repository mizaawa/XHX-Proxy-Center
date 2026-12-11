package service

import (
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// The handler may already have replaced the body model for a channel or pool
// route. Use the ingress identity only for the client envelope, never for
// upstream selection, usage observation or billing.
func chatClientResponseModel(c *gin.Context, account *Account, fallback string) string {
	if !account.IsRaccoon() || c == nil || c.Request == nil {
		return fallback
	}
	ctx := c.Request.Context()
	if public, ok := RequestedPublicModelFromContext(ctx); ok {
		return public
	}
	if requested, _ := ctx.Value(ctxkey.Model).(string); requested != "" {
		return requested
	}
	return fallback
}

// Called after native chunk validation and observation. Raccoon may echo a
// deployment ID even without a gateway mapping. Edit only an existing Chat
// model field, retaining SSE framing and opaque provider/tool payloads.
func rewriteRaccoonChatChunkModel(line, clientModel string) string {
	payload, ok := extractOpenAISSEDataLine(line)
	if !ok || clientModel == "" {
		return line
	}
	m := gjson.Get(payload, "model")
	if m.Type != gjson.String || m.Str == "" || m.Str == clientModel {
		return line
	}
	patched, err := sjson.Set(payload, "model", clientModel)
	if err != nil {
		return line
	}
	return line[:len(line)-len(payload)] + patched
}
