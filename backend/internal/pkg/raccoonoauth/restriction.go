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
