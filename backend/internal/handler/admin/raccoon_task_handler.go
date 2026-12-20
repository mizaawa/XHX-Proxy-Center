package admin

import (
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// RaccoonTaskHandler exposes the Raccoon daily activity task admin API.
type RaccoonTaskHandler struct {
	svc *service.RaccoonTaskService
}

func NewRaccoonTaskHandler(svc *service.RaccoonTaskService) *RaccoonTaskHandler {
	return &RaccoonTaskHandler{svc: svc}
}

type updateRaccoonTaskScheduleRequest struct {
	Enabled bool   `json:"enabled"`
	Time    string `json:"time"`
}

// Overview GET /api/v1/admin/raccoon-tasks/overview
func (h *RaccoonTaskHandler) Overview(c *gin.Context) {
	if h.svc == nil {
		response.InternalError(c, "小浣熊任务服务不可用")
		return
	}
	result, err := h.svc.Overview(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, result)
}

// StartManual POST /api/v1/admin/raccoon-tasks/run
func (h *RaccoonTaskHandler) StartManual(c *gin.Context) {
	if h.svc == nil {
		response.InternalError(c, "小浣熊任务服务不可用")
		return
	}
	run, err := h.svc.StartManualRun(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Accepted(c, gin.H{"run": run})
}

// GetSchedule GET /api/v1/admin/raccoon-tasks/schedule
func (h *RaccoonTaskHandler) GetSchedule(c *gin.Context) {
	if h.svc == nil {
		response.InternalError(c, "小浣熊任务服务不可用")
		return
	}
	schedule, err := h.svc.GetSchedule(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, schedule)
}

// UpdateSchedule PUT /api/v1/admin/raccoon-tasks/schedule
func (h *RaccoonTaskHandler) UpdateSchedule(c *gin.Context) {
	if h.svc == nil {
		response.InternalError(c, "小浣熊任务服务不可用")
		return
	}
	var req updateRaccoonTaskScheduleRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "请求格式无效")
		return
	}
	schedule, err := h.svc.UpdateSchedule(c.Request.Context(), req.Enabled, strings.TrimSpace(req.Time))
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, schedule)
}

// ListRuns GET /api/v1/admin/raccoon-tasks/runs?status=active|completed|all&limit=10
func (h *RaccoonTaskHandler) ListRuns(c *gin.Context) {
	if h.svc == nil {
		response.InternalError(c, "小浣熊任务服务不可用")
		return
	}
	filter := strings.TrimSpace(c.DefaultQuery("status", "all"))
	limit := 0
	if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 {
			response.BadRequest(c, "limit 参数无效")
			return
		}
		limit = parsed
	}
	runs, err := h.svc.ListRuns(c.Request.Context(), filter, limit)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, runs)
}
