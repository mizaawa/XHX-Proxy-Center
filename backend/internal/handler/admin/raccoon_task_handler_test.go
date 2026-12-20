package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type raccoonTaskHandlerRepoStub struct {
	states map[string]map[int64]*service.RaccoonCheckinState
}

func (r *raccoonTaskHandlerRepoStub) SaveRaccoonCheckinState(context.Context, *service.RaccoonCheckinState) error {
	return nil
}
func (r *raccoonTaskHandlerRepoStub) ListRaccoonCheckinStates(_ context.Context, date string) (map[int64]*service.RaccoonCheckinState, error) {
	if r.states == nil {
		return map[int64]*service.RaccoonCheckinState{}, nil
	}
	return r.states[date], nil
}
func (r *raccoonTaskHandlerRepoStub) CreateRaccoonTaskRun(context.Context, *service.RaccoonTaskRun, []*service.RaccoonTaskRunItem) (*service.RaccoonTaskRun, error) {
	return nil, errors.New("not used")
}
func (r *raccoonTaskHandlerRepoStub) CreateScheduledRaccoonTaskRun(context.Context, *service.RaccoonTaskRun, []*service.RaccoonTaskRunItem) (*service.RaccoonTaskRun, bool, error) {
	return nil, false, nil
}
func (r *raccoonTaskHandlerRepoStub) HasScheduledRaccoonTaskRun(context.Context, string) (bool, error) {
	return false, nil
}
func (r *raccoonTaskHandlerRepoStub) MarkRaccoonTaskRunItemRunning(context.Context, int64, int64, time.Time) error {
	return nil
}
func (r *raccoonTaskHandlerRepoStub) FinishRaccoonTaskRunItem(context.Context, int64, int64, string, string, string, time.Time) error {
	return nil
}
func (r *raccoonTaskHandlerRepoStub) FinishRaccoonTaskRun(context.Context, int64, string, string, time.Time) error {
	return nil
}
func (r *raccoonTaskHandlerRepoStub) ListRaccoonTaskRuns(context.Context, string, int) ([]*service.RaccoonTaskRun, error) {
	return []*service.RaccoonTaskRun{}, nil
}
func (r *raccoonTaskHandlerRepoStub) ListRaccoonTaskRunItems(context.Context, []int64) (map[int64][]service.RaccoonTaskRunItem, error) {
	return map[int64][]service.RaccoonTaskRunItem{}, nil
}
func (r *raccoonTaskHandlerRepoStub) FailInterruptedRaccoonTaskRuns(context.Context, time.Time) error {
	return nil
}

type raccoonHandlerAccountRepo struct {
	service.AccountRepository
	accounts []service.Account
}

func (r *raccoonHandlerAccountRepo) ListByPlatform(_ context.Context, platform string) ([]service.Account, error) {
	out := []service.Account{}
	for _, a := range r.accounts {
		if a.Platform == platform && a.Status == service.StatusActive {
			out = append(out, a)
		}
	}
	return out, nil
}

type raccoonHandlerSettingRepo struct{ values map[string]string }

func (r *raccoonHandlerSettingRepo) Get(context.Context, string) (*service.Setting, error) {
	return nil, service.ErrSettingNotFound
}
func (r *raccoonHandlerSettingRepo) GetValue(_ context.Context, key string) (string, error) {
	v, ok := r.values[key]
	if !ok {
		return "", service.ErrSettingNotFound
	}
	return v, nil
}
func (r *raccoonHandlerSettingRepo) Set(_ context.Context, key, value string) error {
	r.values[key] = value
	return nil
}
func (r *raccoonHandlerSettingRepo) GetMultiple(context.Context, []string) (map[string]string, error) {
	return map[string]string{}, nil
}
func (r *raccoonHandlerSettingRepo) SetMultiple(context.Context, map[string]string) error { return nil }
func (r *raccoonHandlerSettingRepo) GetAll(context.Context) (map[string]string, error) {
	return map[string]string{}, nil
}
func (r *raccoonHandlerSettingRepo) Delete(context.Context, string) error { return nil }

func newRaccoonTaskHandlerTestRouter(accounts ...service.Account) (*gin.Engine, *service.RaccoonTaskService) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	svc := service.NewRaccoonTaskService(&raccoonHandlerAccountRepo{accounts: accounts}, &raccoonTaskHandlerRepoStub{}, &raccoonHandlerSettingRepo{values: map[string]string{}}, nil, nil)
	handler := NewRaccoonTaskHandler(svc)
	group := router.Group("/api/v1/admin/raccoon-tasks")
	group.GET("/schedule", handler.GetSchedule)
	group.PUT("/schedule", handler.UpdateSchedule)
	group.GET("/runs", handler.ListRuns)
	group.GET("/overview", handler.Overview)
	group.POST("/run", handler.StartManual)
	return router, svc
}

func TestRaccoonTaskHandlerScheduleRoundTripAndValidation(t *testing.T) {
	router, _ := newRaccoonTaskHandlerTestRouter()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/raccoon-tasks/schedule", nil)
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	var envelope struct {
		Code int                         `json:"code"`
		Data service.RaccoonTaskSchedule `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &envelope))
	require.Equal(t, 0, envelope.Code)
	require.Equal(t, "09:00", envelope.Data.Time)

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/raccoon-tasks/schedule", bytes.NewBufferString(`{"enabled":true,"time":"08:30"}`))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &envelope))
	require.True(t, envelope.Data.Enabled)
	require.Equal(t, "08:30", envelope.Data.Time)

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/raccoon-tasks/schedule", bytes.NewBufferString(`{"enabled":true,"time":"24:99"}`))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestRaccoonTaskHandlerRunReturnsAcceptedOrConflictOrNoAccounts(t *testing.T) {
	router, _ := newRaccoonTaskHandlerTestRouter()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/raccoon-tasks/run", nil)
	router.ServeHTTP(rec, req)
	// No accounts configured in this router → 400 RACCOON_TASK_NO_ACCOUNTS.
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "RACCOON_TASK_NO_ACCOUNTS")
}

func TestRaccoonTaskHandlerRunsAndOverviewReturnOK(t *testing.T) {
	now := time.Now().UTC()
	router, _ := newRaccoonTaskHandlerTestRouter(service.Account{ID: 77, Name: "raccoon", Platform: service.PlatformRaccoon, Type: service.AccountTypeOAuth, Status: service.StatusActive, Schedulable: true, CreatedAt: now, UpdatedAt: now})
	for _, path := range []string{"/api/v1/admin/raccoon-tasks/runs?status=all", "/api/v1/admin/raccoon-tasks/overview"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, path)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/raccoon-tasks/runs?limit=abc", nil)
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestAccountHandlerListAndDetailAttachRaccoonCheckinBadge(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	adminSvc := newStubAdminService()
	now := time.Now().UTC()
	adminSvc.accounts = []service.Account{
		{
			ID: 950, Name: "raccoon-a", Platform: service.PlatformRaccoon, Type: service.AccountTypeOAuth,
			Status: service.StatusActive, Schedulable: true, Concurrency: 1, CreatedAt: now, UpdatedAt: now,
		},
		{
			ID: 951, Name: "raccoon-b", Platform: service.PlatformRaccoon, Type: service.AccountTypeOAuth,
			Status: service.StatusActive, Schedulable: true, Concurrency: 1, CreatedAt: now, UpdatedAt: now,
		},
		{
			ID: 952, Name: "openai-c", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
			Status: service.StatusActive, Schedulable: true, Concurrency: 1, CreatedAt: now, UpdatedAt: now,
		},
	}
	date := now.In(time.FixedZone("CST", 8*3600)).Format("2006-01-02")
	repo := &raccoonTaskHandlerRepoStub{states: map[string]map[int64]*service.RaccoonCheckinState{
		date: {950: {AccountID: 950, Date: date, Status: service.RaccoonCheckinStateSuccess, ReceiptID: "r1"}},
	}}
	svc := service.NewRaccoonTaskService(nil, repo, &raccoonHandlerSettingRepo{values: map[string]string{}}, nil, nil)
	handler := NewAccountHandler(adminSvc, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	handler.SetRaccoonTaskService(svc)
	router.GET("/api/v1/admin/accounts", handler.List)
	router.GET("/api/v1/admin/accounts/:id", handler.GetByID)

	// GetByID uses adminSvc.GetAccount; make the stub return the raccoon account.
	raccoonA := adminSvc.accounts[0]
	adminSvc.getAccountResult = &raccoonA

	// Lite list includes badge for every raccoon account, and no badge for other platforms.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/accounts?page=1&page_size=20&lite=1", nil)
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	var payload struct {
		Data struct {
			Items []struct {
				ID             int64                        `json:"id"`
				RaccoonCheckin *service.RaccoonCheckinBadge `json:"raccoon_checkin"`
			} `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &payload))
	require.Len(t, payload.Data.Items, 3)
	byID := map[int64]*service.RaccoonCheckinBadge{}
	for _, item := range payload.Data.Items {
		byID[item.ID] = item.RaccoonCheckin
	}
	require.NotNil(t, byID[950])
	require.True(t, byID[950].CheckedIn)
	require.Equal(t, "success", byID[950].Status)
	require.NotNil(t, byID[951])
	require.False(t, byID[951].CheckedIn)
	require.Equal(t, "unchecked", byID[951].Status)
	require.Nil(t, byID[952], "non-raccoon account has no checkin badge")

	// Detail response also includes badge.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/admin/accounts/950", nil)
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	var detail struct {
		Code int `json:"code"`
		Data struct {
			ID             int64                        `json:"id"`
			RaccoonCheckin *service.RaccoonCheckinBadge `json:"raccoon_checkin"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))
	require.Equal(t, 0, detail.Code)
	require.NotNil(t, detail.Data.RaccoonCheckin)
	require.True(t, detail.Data.RaccoonCheckin.CheckedIn)
	_ = response.Success
}
