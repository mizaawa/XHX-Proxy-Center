package admin

import (
	"github.com/Wei-Shaw/sub2api/internal/pkg/egressusage"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/gin-gonic/gin"
)

func (h *SettingHandler) GetEgressUsageSettings(c *gin.Context) {
	v, err := h.settingService.EgressUsageSettings(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, v)
}
func (h *SettingHandler) UpdateEgressUsageSettings(c *gin.Context) {
	var v egressusage.Config
	if err := c.ShouldBindJSON(&v); err != nil {
		response.BadRequest(c, "Invalid cache simulation settings")
		return
	}
	if err := v.Validate(); err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	if err := h.settingService.SetEgressUsageSettings(c.Request.Context(), v); err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, v)
}
