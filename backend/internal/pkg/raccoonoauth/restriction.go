package raccoonoauth

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

// IsCloudflareBotBlockResponse reports Cloudflare's WAF bot-signature response
// (error code 1010). The upstream never reached the account API, so this is a
// request/edge-level failure and must not disable the account.
func IsCloudflareBotBlockResponse(body []byte) bool {
	normalized := strings.ToLower(strings.TrimSpace(string(body)))
	var payload any
	if json.Unmarshal(body, &payload) == nil {
		return containsCloudflareBotBlockCode(payload)
	}
	return strings.Contains(normalized, "error code: 1010")
}

func containsCloudflareBotBlockCode(value any) bool {
	switch node := value.(type) {
	case map[string]any:
		cloudflareError := false
		for key, child := range node {
			if strings.EqualFold(key, "cloudflare_error") {
				if is, ok := child.(bool); ok && is {
					cloudflareError = true
				}
			}
		}
		for key, child := range node {
			if strings.EqualFold(key, "error_name") {
				if name, ok := child.(string); ok && strings.EqualFold(strings.TrimSpace(name), "browser_signature_banned") {
					return true
				}
			}
			if cloudflareError && (strings.EqualFold(key, "code") || strings.EqualFold(key, "error_code")) {
				if isCloudflareBotBlockCode(child) {
					return true
				}
			}
			if containsCloudflareBotBlockCode(child) {
				return true
			}
		}
	case []any:
		for _, child := range node {
			if containsCloudflareBotBlockCode(child) {
				return true
			}
		}
	}
	return false
}

func isCloudflareBotBlockCode(value any) bool {
	switch code := value.(type) {
	case float64:
		return code == 1010
	case json.Number:
		return code == "1010"
	case string:
		return strings.TrimSpace(code) == "1010"
	default:
		return false
	}
}

// Raccoon uses both desktop and OpenAI error envelopes. Only consider the
// structured code, never numbers in messages or echoed request content.
func errorCode(body []byte) string {
	if !gjson.ValidBytes(body) {
		return ""
	}
	root := gjson.ParseBytes(body)
	if code := root.Get("error.code"); code.Exists() {
		return code.String()
	}
	return root.Get("code").String()
}

// IsClientRestriction requires validation of this login after cooldown.
func IsClientRestriction(status int, body []byte) bool {
	return (status == http.StatusTooManyRequests || status == http.StatusForbidden) &&
		errorCode(body) == "200109" && !IsCloudflareBotBlockResponse(body)
}

// IsTransientRateLimit identifies a throttled request without marking the
// login as restricted. Some endpoints wrap a rate limit in HTTP 403.
func IsTransientRateLimit(status int, headers http.Header, body []byte) bool {
	if status != http.StatusForbidden && status != http.StatusTooManyRequests {
		return false
	}
	code := errorCode(body)
	if code == "200109" || code == "1000007" || IsCloudflareBotBlockResponse(body) {
		return false
	}
	if status == http.StatusTooManyRequests || retryDelay(headers.Get("Retry-After"), time.Now()) > 0 {
		return true
	}
	switch code {
	case "429", "200001", "rate_limit_exceeded", "rate_limit_error", "too_many_requests":
		return true
	}
	return gjson.ValidBytes(body) && (gjson.GetBytes(body, "error.type").String() == "rate_limit_error" ||
		gjson.GetBytes(body, "type").String() == "rate_limit_error")
}

// IsInsufficientPoints requires the provider code or the exact native error
// if a relay redacted that code.
func IsInsufficientPoints(status int, body []byte) bool {
	if status != http.StatusBadRequest && status != http.StatusForbidden {
		return false
	}
	switch errorCode(body) {
	case "1000007":
		return !IsCloudflareBotBlockResponse(body)
	case "", "***":
		return gjson.ValidBytes(body) && gjson.GetBytes(body, "error.type").String() == "invalid_request_error" &&
			gjson.GetBytes(body, "error.message").String() == "积分余额不足，请充值后重试" && !IsCloudflareBotBlockResponse(body)
	}
	return false
}
