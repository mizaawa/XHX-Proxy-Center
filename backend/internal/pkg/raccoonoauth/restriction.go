package raccoonoauth

import (
	"encoding/json"
	"net/http"
)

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
