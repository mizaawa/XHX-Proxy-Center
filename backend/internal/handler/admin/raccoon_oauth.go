package admin

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/raccoonoauth"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// PrepareRaccoonCredentials belongs to the authenticated admin account routes.
// Native callbacks lack OAuth state; only an explicit submission in the admin
// session is accepted. This is not a public callback receiver or OS URL handler.
func (h *AccountHandler) PrepareRaccoonCredentials(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1024*1024)
	var input struct {
		Credentials json.RawMessage `json:"credentials"`
		Callback    string          `json:"callback"`
		ProxyID     *int64          `json:"proxy_id"`
	}
	if c.ShouldBindJSON(&input) != nil {
		response.BadRequest(c, "Invalid native credential input")
		return
	}
	input.Callback = strings.TrimSpace(input.Callback)
	hasCredentials := len(input.Credentials) > 0 && string(input.Credentials) != "null"
	if hasCredentials == (input.Callback != "") {
		response.BadRequest(c, "Supply either native credentials or a callback/code")
		return
	}
	if h.accountTestService == nil {
		response.Error(c, http.StatusServiceUnavailable, "Raccoon service unavailable")
		return
	}
	var proxy *service.Proxy
	if input.ProxyID != nil {
		var err error
		proxy, err = h.adminService.GetProxy(c.Request.Context(), *input.ProxyID)
		if err != nil || proxy == nil {
			response.BadRequest(c, "Configured proxy unavailable")
			return
		}
	}
	result, err := h.accountTestService.PrepareRaccoonCredentials(c.Request.Context(), input.Credentials, input.Callback, proxy)
	if err != nil {
		if errors.Is(err, raccoonoauth.ErrAccountRestricted) {
			response.Error(c, http.StatusForbidden, raccoonoauth.ErrAccountRestricted.Error())
			return
		}
		var upstream *raccoonoauth.StatusError
		if errors.As(err, &upstream) && upstream.Status == http.StatusTooManyRequests {
			if upstream.RetryAfter > 0 {
				c.Header("Retry-After", strconv.FormatInt(int64(upstream.RetryAfter.Seconds()+0.5), 10))
			}
			response.Error(c, http.StatusTooManyRequests, "Raccoon is rate limiting requests; retry later")
			return
		}
		response.BadRequest(c, err.Error())
		return
	}
	response.Success(c, result)
}
