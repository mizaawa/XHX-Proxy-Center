package raccoonoauth

import (
	"encoding/json"
	"net/http"
	"strings"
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

// IsClientRestriction distinguishes a provider-imposed account restriction from
// transient capacity limits. The provider gives no precise reset timestamp.
func IsClientRestriction(status int, body []byte) bool {
	if status != http.StatusTooManyRequests {
		return false
	}
	var response struct {
		Error struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	return json.Unmarshal(body, &response) == nil && response.Error.Code == 200109
}

// IsInsufficientPoints is specific to Raccoon's native chat error envelope.
// Some relays redact the numeric code. Never match substrings of echoed input
// or let a translated message override an unrelated explicit code.
func IsInsufficientPoints(status int, body []byte) bool {
	if status != http.StatusBadRequest {
		return false
	}
	var response struct {
		Error struct {
			Code    json.RawMessage `json:"code"`
			Message string          `json:"message"`
			Type    string          `json:"type"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &response) != nil {
		return false
	}
	switch string(response.Error.Code) {
	case "1000007", `"1000007"`:
		return true
	case "", `"***"`, "null", `""`:
		return response.Error.Type == "invalid_request_error" && response.Error.Message == "积分余额不足，请充值后重试"
	}
	return false
}
