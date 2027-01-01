//go:build unit

package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/raccoonoauth"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/stretchr/testify/require"
)

// raccoonCheckinMockUpstream simulates the four activity endpoints and the
// chat completion SSE response. It records each request for assertions.
type raccoonCheckinMockUpstream struct {
	HTTPUpstream
	mu           sync.Mutex
	requests     []*http.Request
	bodies       map[string][]string
	checkinBody  string // status returned by local_turns/status, default pending→first_success
	statusCalls  int
	calendar     string
	noConsent    bool
	completeBody string
	caseNone     bool
	chatStatus   int
	chatBody     string
}

func (u *raccoonCheckinMockUpstream) Do(req *http.Request, proxyURL string, accountID int64, accountConcurrency int) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
		_ = req.Body.Close()
		req.Body = io.NopCloser(strings.NewReader(string(body)))
	}
	u.mu.Lock()
	u.requests = append(u.requests, req)
	if u.bodies == nil {
		u.bodies = map[string][]string{}
	}
	path := req.URL.Host + req.URL.Path
	u.bodies[path] = append(u.bodies[path], string(body))
	u.mu.Unlock()

	respond := func(status int, payload string) *http.Response {
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(payload))}
	}
	switch {
	case req.URL.Host == "xiaohuanxiong.com" && strings.HasPrefix(req.URL.Path, "/api/web/office/v3/activity_cases") && req.Method == http.MethodGet:
		if u.caseNone {
			return respond(200, `{"biz_code":"OK","code":0,"data":{"activity_code":"2026-winter","cases":[]}}`), nil
		}
		return respond(200, `{"biz_code":"OK","code":0,"data":{"activity_code":"2026-winter","cases":[{"example_id":"ex-1","activity_code":"2026-winter","name":"生产班组交接待办表","prompt":"请完成任务","date":"`+req.URL.Query().Get("date")+`","available":true}]}}`), nil
	case req.URL.Host == "community.xiaohuanxiong.com" && strings.HasSuffix(req.URL.Path, "/checkin/calendar"):
		status := u.calendar
		if status == "" {
			status = "today"
		}
		return respond(200, `{"biz_code":"success","data":{"activity_status":"active","cycles":[{"days":[{"date":"2026-12-20","status":"`+status+`"}]}]}}`), nil
	case req.URL.Host == "community.xiaohuanxiong.com" && strings.HasSuffix(req.URL.Path, "/winter/consent"):
		if req.Method == http.MethodGet {
			return respond(200, `{"biz_code":"success","data":{"accepted":false}}`), nil
		}
		if u.noConsent {
			return respond(200, `{"biz_code":"success","data":{"accepted":false}}`), nil
		}
		return respond(200, `{"biz_code":"success","data":{"accepted":true}}`), nil
	case strings.HasSuffix(req.URL.Path, "/local_turns/status"):
		u.mu.Lock()
		u.statusCalls++
		u.mu.Unlock()
		checkin := u.checkinBody
		if checkin == "" {
			checkin = `{"status":"first_success","checkin_date":"2026-12-20","receipt_id":"777"}`
		}
		return respond(200, `{"biz_code":"OK","code":0,"data":{"activity_code":"2026-winter","session_id":"`+sessionFromBody(body)+`","turn_id":"`+turnFromBody(body)+`","checkin":`+checkin+`}}`), nil
	case strings.HasSuffix(req.URL.Path, "/local_turns/complete"):
		checkin := u.completeBody
		if checkin == "" {
			checkin = `{"status":"pending"}`
		}
		return respond(200, `{"biz_code":"OK","code":0,"data":{"activity_code":"2026-winter","session_id":"`+sessionFromBody(body)+`","turn_id":"`+turnFromBody(body)+`","checkin":`+checkin+`}}`), nil
	case req.URL.Path == "/api/web/office/v3/activity_cases/local_turns":
		return respond(200, `{"biz_code":"OK","code":0,"data":{"activity_code":"2026-winter","session_id":"`+sessionFromBody(body)+`","turn_id":"`+turnFromBody(body)+`"}}`), nil
	case req.URL.Path == "/api/web/llm/v2/chat/completions":
		if u.chatStatus != 0 {
			return respond(u.chatStatus, u.chatBody), nil
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n"))}, nil
	}
	return respond(404, `{}`), nil
}

var localTurnField = regexp.MustCompile(`"(session_id|turn_id)":"([^"]+)"`)

func localTurnValue(body []byte, field string) string {
	var payload map[string]string
	if json.Unmarshal(body, &payload) == nil {
		return payload[field]
	}
	return ""
}
func sessionFromBody(body []byte) string { return localTurnValue(body, "session_id") }
func turnFromBody(body []byte) string    { return localTurnValue(body, "turn_id") }

func (u *raccoonCheckinMockUpstream) findRequest(host, path string) *http.Request {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, req := range u.requests {
		if req.URL.Host == host && req.URL.Path == path {
			return req
		}
	}
	return nil
}

func newRaccoonTestClient(upstream HTTPUpstream, account *Account, now time.Time) *raccoonClient {
	client := newRaccoonCheckinClient(upstream, account)
	client.now = func() time.Time { return now }
	client.pollInterval = time.Millisecond
	client.completionWindow = 20 * time.Millisecond
	return client
}

func TestRaccoonCheckinProtocolHeadersAndFlow(t *testing.T) {
	upstream := &raccoonCheckinMockUpstream{}
	account := raccoonTestAccount()
	account.Credentials["office_identity"] = "org-checkin"
	fixedNow := time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)
	client := newRaccoonTestClient(upstream, account, fixedNow)

	result, err := client.runCheckin(context.Background(), account.GetCredential("access_token"))
	require.NoError(t, err)
	require.Equal(t, "first_success", result.Status)
	require.Equal(t, "777", result.ReceiptID)
	require.Equal(t, "2026-12-20", result.CheckinDate)

	// Order: calendar → consent GET → consent POST → activity case → local turn register → chat → complete → status.
	var paths []string
	for _, req := range upstream.requests {
		paths = append(paths, req.URL.Host+req.URL.Path)
	}
	require.Equal(t, []string{
		"community.xiaohuanxiong.com/api/web/community/v1/activities/2026-winter/checkin/calendar",
		"xiaohuanxiong.com/api/web/office/v3/activity_cases",
		"community.xiaohuanxiong.com/api/web/community/v1/winter/consent",
		"community.xiaohuanxiong.com/api/web/community/v1/winter/consent",
		"xiaohuanxiong.com/api/web/office/v3/activity_cases/local_turns",
		"xiaohuanxiong.com/api/web/llm/v2/chat/completions",
		"xiaohuanxiong.com/api/web/office/v3/activity_cases/local_turns/complete",
		"xiaohuanxiong.com/api/web/office/v3/activity_cases/local_turns/status",
	}, paths)

	calendarReq := upstream.findRequest("community.xiaohuanxiong.com", "/api/web/community/v1/activities/2026-winter/checkin/calendar")
	require.Empty(t, calendarReq.Header.Get("X-Org-Code"), "renderer community helper sends only Authorization")
	consentReq := upstream.findRequest("community.xiaohuanxiong.com", "/api/web/community/v1/winter/consent")
	require.Empty(t, consentReq.Header.Get("X-Org-Code"))

	reg := upstream.findRequest("xiaohuanxiong.com", "/api/web/office/v3/activity_cases/local_turns")
	require.Equal(t, "raccoon-work", reg.Header.Get("X-Client-Name"))
	require.Equal(t, "desktop-"+raccoonDesktopOS(), reg.Header.Get("X-Client-Platform"))
	require.Equal(t, "1.3.9", reg.Header.Get("X-Client-Version"))
	require.Equal(t, "background", reg.Header.Get("X-Client-Page"))
	require.Empty(t, reg.Header.Get("X-Org-Code"))
	require.Empty(t, reg.Header.Get("X-Client-Channel"))
	var regPayload map[string]string
	require.NoError(t, json.Unmarshal([]byte(upstream.bodies["xiaohuanxiong.com/api/web/office/v3/activity_cases/local_turns"][0]), &regPayload))
	sessionID, turnID := regPayload["session_id"], regPayload["turn_id"]
	require.Regexp(t, `^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`, sessionID)
	require.Equal(t, raccoonActivityTurnID(sessionID, raccoonActivityCode), turnID)

	chat := upstream.findRequest("xiaohuanxiong.com", "/api/web/llm/v2/chat/completions")
	require.Equal(t, sessionID, chat.Header.Get(raccoonSessionIDHeader))
	require.Equal(t, turnID, chat.Header.Get(raccoonTurnIDHeader))
	require.Equal(t, "请完成任务", chat.Header.Get(raccoonTitleHeader))
	// The check-in turn must NOT carry X-RACCOON-Call-Kind.
	require.Empty(t, chat.Header.Get(raccoonCallKindHeader))
	require.Equal(t, "AsyncOpenAI/Python 2.8.0", chat.Header.Get("User-Agent"))
	require.Equal(t, "v1.3.9", chat.Header.Get("X-Client-Version"))
	require.Equal(t, "org-checkin", chat.Header.Get("X-Org-Code"))
	require.Equal(t, "Bearer "+account.GetCredential("access_token"), chat.Header.Get("Authorization"))

	var chatPayload map[string]any
	require.NoError(t, json.Unmarshal([]byte(upstream.bodies["xiaohuanxiong.com/api/web/llm/v2/chat/completions"][0]), &chatPayload))
	require.Equal(t, raccoonCheckinModel, chatPayload["model"])
	require.Equal(t, true, chatPayload["stream"])
	require.Equal(t, float64(100000), chatPayload["max_tokens"])
	require.Equal(t, raccoonActivityCode, localTurnValue([]byte(upstream.bodies["xiaohuanxiong.com/api/web/office/v3/activity_cases/local_turns"][0]), "activity_code"))

	// No header override leaked the call kind or cookie.
	for _, req := range upstream.requests {
		require.Empty(t, req.Header.Get("Cookie"))
		require.Empty(t, req.Header.Get("X-Api-Key"))
	}
}

func TestRaccoonCheckinTurnIDMatchesDesktopUUIDv5(t *testing.T) {
	// Verified against the desktop client's uuid5(NAMESPACE_URL, JSON.stringify([...])).
	require.Equal(t, "2077781e-e9e9-5470-8008-16d39c996dae", raccoonActivityTurnID("201ce251-d994-4dcd-ac94-8a6330dc3791", "2026-winter"))
}

func TestRaccoonCheckinSkipsWhenCalendarChecked(t *testing.T) {
	upstream := &raccoonCheckinMockUpstream{calendar: "checked_auto"}
	account := raccoonTestAccount()
	client := newRaccoonTestClient(upstream, account, time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC))
	result, err := client.runCheckin(context.Background(), account.GetCredential("access_token"))
	require.NoError(t, err)
	require.Equal(t, "already_done", result.Status)
	require.Len(t, upstream.requests, 1, "calendar checked must skip consent/case/chat")
}

func TestRaccoonCheckinAlreadyDoneFromStatus(t *testing.T) {
	upstream := &raccoonCheckinMockUpstream{checkinBody: `{"status":"already_done"}`}
	account := raccoonTestAccount()
	client := newRaccoonTestClient(upstream, account, time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC))
	result, err := client.runCheckin(context.Background(), account.GetCredential("access_token"))
	require.NoError(t, err)
	require.Equal(t, "already_done", result.Status)
	require.NotNil(t, upstream.findRequest("xiaohuanxiong.com", "/api/web/office/v3/activity_cases/local_turns/complete"))
}

func TestRaccoonCheckinIneligibleCompletesOnceBeforeStatus(t *testing.T) {
	upstream := &raccoonCheckinMockUpstream{checkinBody: `{"status":"ineligible"}`}
	account := raccoonTestAccount()
	client := newRaccoonTestClient(upstream, account, time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC))
	result, err := client.runCheckin(context.Background(), account.GetCredential("access_token"))
	require.NoError(t, err)
	require.Equal(t, "ineligible", result.Status)
	completeCalls := 0
	for _, req := range upstream.requests {
		if strings.HasSuffix(req.URL.Path, "/local_turns/complete") {
			completeCalls++
		}
	}
	require.Equal(t, 1, completeCalls, "desktop calls complete once before polling status")
}

func TestRaccoonCheckinPendingTimesOut(t *testing.T) {
	upstream := &raccoonCheckinMockUpstream{checkinBody: `{"status":"pending"}`}
	account := raccoonTestAccount()
	client := newRaccoonTestClient(upstream, account, time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC))
	result, err := client.runCheckin(context.Background(), account.GetCredential("access_token"))
	require.NoError(t, err)
	require.Equal(t, "pending", result.Status)
	require.Greater(t, upstream.statusCalls, 1)
}

func TestRaccoonCheckinConsentRejected(t *testing.T) {
	upstream := &raccoonCheckinMockUpstream{noConsent: true}
	account := raccoonTestAccount()
	client := newRaccoonTestClient(upstream, account, time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC))
	_, err := client.runCheckin(context.Background(), account.GetCredential("access_token"))
	require.Error(t, err)
	require.Nil(t, upstream.findRequest("xiaohuanxiong.com", "/api/web/llm/v2/chat/completions"))
}

func TestRaccoonCheckinChatRestrictionMapsToErrAccountRestricted(t *testing.T) {
	upstream := &raccoonCheckinMockUpstream{chatStatus: 429, chatBody: `{"error":{"code":200109}}`}
	account := raccoonTestAccount()
	client := newRaccoonTestClient(upstream, account, time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC))
	_, err := client.runCheckin(context.Background(), account.GetCredential("access_token"))
	require.ErrorIs(t, err, raccoonoauth.ErrAccountRestricted)
}

func TestRaccoonCheckinCooldownStopsAtRejectedStep(t *testing.T) {
	for _, tc := range []struct {
		name       string
		step       int
		status     int
		body       string
		restricted bool
	}{
		{"calendar", 1, 403, `{"code":"200109"}`, true},
		{"anonymous case", 2, 403, `{"code":"200109"}`, false},
		{"consent post", 4, 403, `{"message":"private"}`, false},
		{"create", 5, 403, `{"error":{"code":"200109"}}`, true},
		{"chat", 6, 429, `{"error":{"code":200109}}`, true},
		{"complete", 7, 403, `{"code":200109}`, true},
		{"poll", 8, 403, `{"error":{"type":"rate_limit_error"}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := &raccoonCheckinMockUpstream{}
			calls := 0
			upstream := raccoonUpstreamFunc(func(req *http.Request, proxy string, id int64, concurrency int) (*http.Response, error) {
				calls++
				if calls != tc.step {
					return mock.Do(req, proxy, id, concurrency)
				}
				response := raccoonBalanceResponse(tc.status, tc.body)
				response.Header.Set("Retry-After", "78")
				return response, nil
			})
			a := raccoonTestAccount()
			repo := &raccoonRestrictionRepo{}
			repo.account = a
			gateway := &OpenAIGatewayService{accountRepo: repo, httpUpstream: upstream}
			svc := NewRaccoonTaskService(repo, newRaccoonTaskRepoStub(), newRaccoonSettingRepoStub(), gateway, upstream)
			svc.now = func() time.Time { return time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC) }
			svc.pollInterval = time.Millisecond
			status, message, _, _ := svc.processAccount(context.Background(), a, "2026-12-20")
			require.Equal(t, RaccoonTaskItemStatusFailed, status)
			require.NotContains(t, message, "private")
			require.Equal(t, tc.step, calls)
			require.Equal(t, StatusActive, a.Status)
			require.True(t, a.Schedulable)
			require.Equal(t, tc.restricted, raccoonRestrictionPending(a))
			if tc.restricted {
				require.Equal(t, 1, repo.calls)
				require.NotNil(t, a.RateLimitResetAt)
				require.WithinDuration(t, time.Now().Add(78*time.Second), *a.RateLimitResetAt, 2*time.Second)
			} else {
				require.Zero(t, repo.calls+repo.transientCalls)
				require.True(t, a.IsSchedulable())
				require.Nil(t, a.RateLimitResetAt)
				if tc.step == 2 {
					return // Anonymous activity lookup does not use this login.
				}
			}
			_, _, _, _ = svc.processAccount(context.Background(), a, "2026-12-20")
			require.Equal(t, tc.step, calls, "do not repeat a check-in during cooldown")
		})
	}
}

func TestRaccoonTaskTransportRejectsForeignOrigin(t *testing.T) {
	upstream := &raccoonCheckinMockUpstream{}
	client := newRaccoonCheckinClient(upstream, raccoonTestAccount())
	req, err := http.NewRequest(http.MethodGet, "https://evil.example/api/web/office/v3/activity_cases", nil)
	require.NoError(t, err)
	_, err = client.httpClient().Do(req)
	require.Error(t, err)
	require.Contains(t, err.Error(), "origin mismatch")
	require.Empty(t, upstream.requests)
}

func TestRaccoonTaskTransportUsesAccountProxy(t *testing.T) {
	upstream := &raccoonCheckinMockUpstream{}
	account := raccoonTestAccount()
	proxyID := int64(12)
	account.ProxyID = &proxyID
	account.Proxy = &Proxy{ID: proxyID, Protocol: "http", Host: "127.0.0.1", Port: 8899}
	client := newRaccoonCheckinClient(upstream, account)
	credits, err := client.calendarTodayStatus(context.Background(), "token", "2026-12-20")
	require.NoError(t, err)
	require.Equal(t, "today", credits)
	require.NotEmpty(t, upstream.requests)
}

func TestRaccoonScheduleTimeValidationAndNormalization(t *testing.T) {
	repo := newRaccoonSettingRepoStub()
	svc := NewRaccoonTaskService(nil, nil, repo, nil, nil)

	schedule, err := svc.GetSchedule(context.Background())
	require.NoError(t, err)
	require.False(t, schedule.Enabled)
	require.Equal(t, "09:00", schedule.Time)

	updated, err := svc.UpdateSchedule(context.Background(), true, "7:05")
	require.NoError(t, err)
	require.Equal(t, "07:05", updated.Time)
	require.True(t, updated.Enabled)

	reloaded, err := svc.GetSchedule(context.Background())
	require.NoError(t, err)
	require.Equal(t, updated, reloaded)

	for _, bad := range []string{"25:00", "9:60", "abc", "", "09:00:00"} {
		_, err := svc.UpdateSchedule(context.Background(), true, bad)
		require.ErrorIs(t, err, ErrRaccoonTaskBadSchedule)
	}
}

type raccoonSettingRepoStub struct {
	mu     sync.Mutex
	values map[string]string
}

func newRaccoonSettingRepoStub() *raccoonSettingRepoStub {
	return &raccoonSettingRepoStub{values: map[string]string{}}
}

func (r *raccoonSettingRepoStub) Get(context.Context, string) (*Setting, error) {
	return nil, ErrSettingNotFound
}
func (r *raccoonSettingRepoStub) GetValue(_ context.Context, key string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v, ok := r.values[key]
	if !ok {
		return "", ErrSettingNotFound
	}
	return v, nil
}
func (r *raccoonSettingRepoStub) Set(_ context.Context, key, value string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.values[key] = value
	return nil
}
func (r *raccoonSettingRepoStub) GetMultiple(context.Context, []string) (map[string]string, error) {
	return nil, nil
}
func (r *raccoonSettingRepoStub) SetMultiple(context.Context, map[string]string) error { return nil }
func (r *raccoonSettingRepoStub) GetAll(context.Context) (map[string]string, error) {
	return nil, nil
}
func (r *raccoonSettingRepoStub) Delete(context.Context, string) error { return nil }

// raccoonTaskRepoStub is an in-memory RaccoonTaskRepository for service tests.
type raccoonTaskRepoStub struct {
	mu      sync.Mutex
	nextRun int64
	nextItm int64
	states  map[string]map[int64]*RaccoonCheckinState
	runs    map[int64]*RaccoonTaskRun
	items   map[int64][]*RaccoonTaskRunItem
	order   []int64
}

func newRaccoonTaskRepoStub() *raccoonTaskRepoStub {
	return &raccoonTaskRepoStub{states: map[string]map[int64]*RaccoonCheckinState{}, runs: map[int64]*RaccoonTaskRun{}, items: map[int64][]*RaccoonTaskRunItem{}}
}

func (r *raccoonTaskRepoStub) SaveRaccoonCheckinState(_ context.Context, state *RaccoonCheckinState) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	day := r.states[state.Date]
	if day == nil {
		day = map[int64]*RaccoonCheckinState{}
		r.states[state.Date] = day
	}
	if existing, ok := day[state.AccountID]; ok && existing.Status == RaccoonCheckinStateSuccess && state.Status != RaccoonCheckinStateSuccess {
		return nil
	}
	copyState := *state
	day[state.AccountID] = &copyState
	return nil
}
func (r *raccoonTaskRepoStub) ListRaccoonCheckinStates(_ context.Context, date string) (map[int64]*RaccoonCheckinState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[int64]*RaccoonCheckinState{}
	for id, state := range r.states[date] {
		copyState := *state
		out[id] = &copyState
	}
	return out, nil
}
func (r *raccoonTaskRepoStub) createRun(run *RaccoonTaskRun, items []*RaccoonTaskRunItem) (*RaccoonTaskRun, bool) {
	r.nextRun++
	run.ID = r.nextRun
	clone := *run
	r.runs[run.ID] = &clone
	for _, item := range items {
		r.nextItm++
		it := *item
		it.ID = r.nextItm
		it.RunID = run.ID
		r.items[run.ID] = append(r.items[run.ID], &it)
	}
	r.order = append([]int64{run.ID}, r.order...)
	out := clone
	return &out, true
}
func (r *raccoonTaskRepoStub) CreateRaccoonTaskRun(_ context.Context, run *RaccoonTaskRun, items []*RaccoonTaskRunItem) (*RaccoonTaskRun, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out, _ := r.createRun(run, items)
	return out, nil
}
func (r *raccoonTaskRepoStub) CreateScheduledRaccoonTaskRun(_ context.Context, run *RaccoonTaskRun, items []*RaccoonTaskRunItem) (*RaccoonTaskRun, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, existing := range r.runs {
		if existing.Trigger == RaccoonTaskTriggerScheduled && existing.CheckinDate == run.CheckinDate {
			return nil, false, nil
		}
	}
	out, created := r.createRun(run, items)
	return out, created, nil
}
func (r *raccoonTaskRepoStub) HasScheduledRaccoonTaskRun(_ context.Context, date string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, existing := range r.runs {
		if existing.Trigger == RaccoonTaskTriggerScheduled && existing.CheckinDate == date {
			return true, nil
		}
	}
	return false, nil
}
func (r *raccoonTaskRepoStub) MarkRaccoonTaskRunItemRunning(_ context.Context, runID, accountID int64, startedAt time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, item := range r.items[runID] {
		if item.AccountID == accountID {
			item.Status = RaccoonTaskItemStatusRunning
			t := startedAt
			item.StartedAt = &t
		}
	}
	return nil
}
func (r *raccoonTaskRepoStub) FinishRaccoonTaskRunItem(_ context.Context, runID, accountID int64, status, message, receiptID string, finishedAt time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, item := range r.items[runID] {
		if item.AccountID == accountID {
			item.Status = status
			item.Message = message
			item.ReceiptID = receiptID
			t := finishedAt
			item.FinishedAt = &t
		}
	}
	if run := r.runs[runID]; run != nil {
		run.Succeeded, run.Skipped, run.Failed = 0, 0, 0
		for _, item := range r.items[runID] {
			switch item.Status {
			case RaccoonTaskItemStatusSuccess:
				run.Succeeded++
			case RaccoonTaskItemStatusSkipped:
				run.Skipped++
			case RaccoonTaskItemStatusFailed:
				run.Failed++
			}
		}
	}
	return nil
}
func (r *raccoonTaskRepoStub) FinishRaccoonTaskRun(_ context.Context, runID int64, status, errorMessage string, finishedAt time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if run := r.runs[runID]; run != nil {
		run.Status = status
		run.ErrorMessage = errorMessage
		t := finishedAt
		run.FinishedAt = &t
	}
	return nil
}
func (r *raccoonTaskRepoStub) ListRaccoonTaskRuns(_ context.Context, filter string, limit int) ([]*RaccoonTaskRun, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []*RaccoonTaskRun{}
	for _, id := range r.order {
		run := r.runs[id]
		switch filter {
		case "active":
			if run.Status != RaccoonTaskRunStatusRunning {
				continue
			}
		case "completed":
			if run.Status == RaccoonTaskRunStatusRunning {
				continue
			}
		}
		copyRun := *run
		out = append(out, &copyRun)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}
func (r *raccoonTaskRepoStub) ListRaccoonTaskRunItems(_ context.Context, runIDs []int64) (map[int64][]RaccoonTaskRunItem, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[int64][]RaccoonTaskRunItem{}
	for _, id := range runIDs {
		for _, item := range r.items[id] {
			out[id] = append(out[id], *item)
		}
	}
	return out, nil
}
func (r *raccoonTaskRepoStub) FailInterruptedRaccoonTaskRuns(context.Context, time.Time) error {
	return nil
}

// raccoonTaskAccountRepoStub provides ListByPlatform for task-service tests.
type raccoonTaskAccountRepoStub struct {
	AccountRepository
	accounts []Account
}

func (r *raccoonTaskAccountRepoStub) ListByPlatform(_ context.Context, platform string) ([]Account, error) {
	out := []Account{}
	for _, a := range r.accounts {
		if a.Platform == platform {
			out = append(out, a)
		}
	}
	return out, nil
}
func (r *raccoonTaskAccountRepoStub) GetByID(_ context.Context, id int64) (*Account, error) {
	for i := range r.accounts {
		if r.accounts[i].ID == id {
			copyAccount := r.accounts[i]
			return &copyAccount, nil
		}
	}
	return nil, errors.New("account not found")
}

// newTestAccount builds a minimal raccoon account with a valid non-expiring token.
func newTestRaccoonAccount(id int64, name string) Account {
	account := raccoonTestAccount()
	account.ID = id
	account.Name = name
	return *account
}

func TestRaccoonTaskRunSkipsCheckedInAndProcessesOthers(t *testing.T) {
	upstream := &raccoonCheckinMockUpstream{}
	accounts := []Account{
		newTestRaccoonAccount(1, "acc-one"),
		newTestRaccoonAccount(2, "acc-two"),
		newTestRaccoonAccount(3, "acc-three"),
	}
	accountRepo := &raccoonTaskAccountRepoStub{accounts: accounts}
	taskRepo := newRaccoonTaskRepoStub()
	taskRepo.states["2026-12-20"] = map[int64]*RaccoonCheckinState{
		1: {AccountID: 1, Date: "2026-12-20", Status: RaccoonCheckinStateSuccess, ReceiptID: "111"},
	}
	fixedNow := time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)
	svc := NewRaccoonTaskService(accountRepo, taskRepo, newRaccoonSettingRepoStub(), &OpenAIGatewayService{httpUpstream: upstream}, upstream)
	svc.now = func() time.Time { return fixedNow }
	svc.pollInterval = time.Millisecond

	run, err := svc.StartManualRun(context.Background())
	require.NoError(t, err)
	require.NotNil(t, run)
	require.Equal(t, RaccoonTaskTriggerManual, run.Trigger)
	require.Equal(t, "2026-12-20", run.CheckinDate)
	require.Equal(t, 3, run.Total)
	require.Equal(t, 1, run.Skipped)

	require.Eventually(t, func() bool {
		taskRepo.mu.Lock()
		defer taskRepo.mu.Unlock()
		return taskRepo.runs[run.ID] != nil && taskRepo.runs[run.ID].Status == RaccoonTaskRunStatusCompleted
	}, 5*time.Second, 5*time.Millisecond)

	taskRepo.mu.Lock()
	done := taskRepo.runs[run.ID]
	items := taskRepo.items[run.ID]
	taskRepo.mu.Unlock()
	require.Equal(t, 2, done.Succeeded)
	require.Equal(t, 1, done.Skipped)
	require.Equal(t, 0, done.Failed)
	require.Len(t, items, 3)
	for _, item := range items {
		if item.AccountID == 1 {
			require.Equal(t, RaccoonTaskItemStatusSkipped, item.Status)
			require.Equal(t, "111", item.ReceiptID)
		} else {
			require.Equal(t, RaccoonTaskItemStatusSuccess, item.Status)
			require.Equal(t, "777", item.ReceiptID)
		}
	}
	// Only accounts 2 and 3 ever reached the chat endpoint; account 1 was skipped up front.
	upstream.mu.Lock()
	chatCount := 0
	for _, req := range upstream.requests {
		if req.URL.Path == "/api/web/llm/v2/chat/completions" {
			chatCount++
		}
	}
	upstream.mu.Unlock()
	require.Equal(t, 2, chatCount)

	// A second manual run skips all three because all succeeded today.
	run2, err := svc.StartManualRun(context.Background())
	require.NoError(t, err)
	require.Equal(t, 3, run2.Skipped)
	require.Equal(t, 3, run2.Total)
}

func TestRaccoonTaskRunConcurrencyLimitIsEight(t *testing.T) {
	var current, maxSeen atomic.Int32
	upstream := &concurrencyProbeUpstream{onChat: func() {
		n := current.Add(1)
		for {
			old := maxSeen.Load()
			if n <= old || maxSeen.CompareAndSwap(old, n) {
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
		current.Add(-1)
	}}
	accounts := make([]Account, 0, 20)
	for i := 1; i <= 20; i++ {
		accounts = append(accounts, newTestRaccoonAccount(int64(i), "acc"))
	}
	taskRepo := newRaccoonTaskRepoStub()
	fixedNow := time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)
	svc := NewRaccoonTaskService(&raccoonTaskAccountRepoStub{accounts: accounts}, taskRepo, newRaccoonSettingRepoStub(), &OpenAIGatewayService{httpUpstream: upstream}, upstream)
	svc.now = func() time.Time { return fixedNow }
	svc.pollInterval = time.Millisecond

	run, err := svc.StartManualRun(context.Background())
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		taskRepo.mu.Lock()
		defer taskRepo.mu.Unlock()
		return taskRepo.runs[run.ID].Status == RaccoonTaskRunStatusCompleted
	}, 15*time.Second, 10*time.Millisecond)
	require.Equal(t, int32(8), maxSeen.Load(), "worker pool must cap at 8 concurrent accounts")
	require.Equal(t, 20, taskRepo.runs[run.ID].Succeeded)
}

// concurrencyProbeUpstream wraps raccoonCheckinMockUpstream and invokes onChat
// when the chat completion request starts.
type concurrencyProbeUpstream struct {
	raccoonCheckinMockUpstream
	onChat func()
}

func (u *concurrencyProbeUpstream) Do(req *http.Request, proxyURL string, accountID int64, accountConcurrency int) (*http.Response, error) {
	if strings.HasSuffix(req.URL.Path, "/chat/completions") && req.Method == http.MethodPost {
		u.onChat()
	}
	return u.raccoonCheckinMockUpstream.Do(req, proxyURL, accountID, accountConcurrency)
}

func TestRaccoonTaskRunRejectsConcurrentStart(t *testing.T) {
	release := make(chan struct{})
	upstream := &blockingChatUpstream{release: release}
	accounts := []Account{newTestRaccoonAccount(1, "acc-one")}
	taskRepo := newRaccoonTaskRepoStub()
	fixedNow := time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)
	svc := NewRaccoonTaskService(&raccoonTaskAccountRepoStub{accounts: accounts}, taskRepo, newRaccoonSettingRepoStub(), &OpenAIGatewayService{httpUpstream: upstream}, upstream)
	svc.now = func() time.Time { return fixedNow }
	svc.pollInterval = time.Millisecond

	_, err := svc.StartManualRun(context.Background())
	require.NoError(t, err)
	_, err = svc.StartManualRun(context.Background())
	require.ErrorIs(t, err, ErrRaccoonTaskRunInProgress)
	close(release)
	require.Eventually(t, func() bool {
		taskRepo.mu.Lock()
		defer taskRepo.mu.Unlock()
		for _, run := range taskRepo.runs {
			if run.Status == RaccoonTaskRunStatusRunning {
				return false
			}
		}
		return len(taskRepo.runs) > 0
	}, 5*time.Second, 5*time.Millisecond)
}

type blockingChatUpstream struct {
	raccoonCheckinMockUpstream
	release chan struct{}
}

func (u *blockingChatUpstream) Do(req *http.Request, proxyURL string, accountID int64, accountConcurrency int) (*http.Response, error) {
	if strings.HasSuffix(req.URL.Path, "/chat/completions") {
		<-u.release
	}
	return u.raccoonCheckinMockUpstream.Do(req, proxyURL, accountID, accountConcurrency)
}

func TestRaccoonTaskRunNoAccounts(t *testing.T) {
	taskRepo := newRaccoonTaskRepoStub()
	svc := NewRaccoonTaskService(&raccoonTaskAccountRepoStub{}, taskRepo, newRaccoonSettingRepoStub(), nil, &raccoonCheckinMockUpstream{})
	_, err := svc.StartManualRun(context.Background())
	require.ErrorIs(t, err, ErrRaccoonTaskNoAccounts)
}

func TestRaccoonTaskBadgeReflectsTodayState(t *testing.T) {
	taskRepo := newRaccoonTaskRepoStub()
	taskRepo.states["2026-12-20"] = map[int64]*RaccoonCheckinState{
		5: {AccountID: 5, Date: "2026-12-20", Status: RaccoonCheckinStateSuccess, ReceiptID: "42"},
	}
	svc := NewRaccoonTaskService(&raccoonTaskAccountRepoStub{}, taskRepo, newRaccoonSettingRepoStub(), nil, nil)
	date, badges, err := svc.RaccoonCheckinBadges(context.Background(), time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.Equal(t, "2026-12-20", date)
	require.True(t, badges[5].CheckedIn)
	_, ok := badges[9]
	require.False(t, ok, "accounts without a state have no badge entry")
}

func TestRaccoonTaskCheckScheduleRunsOncePerDayAfterBeijingTime(t *testing.T) {
	taskRepo := newRaccoonTaskRepoStub()
	accounts := []Account{newTestRaccoonAccount(1, "acc-one")}
	upstream := &raccoonCheckinMockUpstream{}
	svc := NewRaccoonTaskService(&raccoonTaskAccountRepoStub{accounts: accounts}, taskRepo, newRaccoonSettingRepoStub(), &OpenAIGatewayService{httpUpstream: upstream}, upstream)
	// 09:00 Beijing == 01:00 UTC.
	base := time.Date(2026, 12, 20, 0, 30, 0, 0, time.UTC)
	now := base
	svc.now = func() time.Time { return now }
	svc.pollInterval = time.Millisecond
	_, err := svc.UpdateSchedule(context.Background(), true, "09:00")
	require.NoError(t, err)

	// Before 09:00 Beijing: no run.
	svc.checkSchedule(context.Background())
	require.Empty(t, taskRepo.runs)

	// At 09:00 Beijing: scheduled run starts.
	now = time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)
	svc.checkSchedule(context.Background())
	require.Eventually(t, func() bool {
		taskRepo.mu.Lock()
		defer taskRepo.mu.Unlock()
		return len(taskRepo.runs) == 1 && taskRepo.runs[1].Status == RaccoonTaskRunStatusCompleted
	}, 5*time.Second, 5*time.Millisecond)
	require.Equal(t, RaccoonTaskTriggerScheduled, taskRepo.runs[1].Trigger)
	// A second tick the same day must not create another scheduled run.
	now = time.Date(2026, 12, 20, 2, 0, 0, 0, time.UTC)
	svc.checkSchedule(context.Background())
	time.Sleep(10 * time.Millisecond)
	require.Len(t, taskRepo.runs, 1)
}

func TestRaccoonTaskCheckScheduleDisabledOrWrongTime(t *testing.T) {
	taskRepo := newRaccoonTaskRepoStub()
	svc := NewRaccoonTaskService(&raccoonTaskAccountRepoStub{}, taskRepo, newRaccoonSettingRepoStub(), nil, nil)
	svc.now = func() time.Time { return time.Date(2026, 12, 20, 5, 0, 0, 0, time.UTC) }
	_, err := svc.UpdateSchedule(context.Background(), false, "09:00")
	require.NoError(t, err)
	svc.checkSchedule(context.Background())
	require.Empty(t, taskRepo.runs)
}

func TestRaccoonTaskRunFailedWhenCalendarUnavailable(t *testing.T) {
	upstream := &failingCalendarUpstream{}
	accounts := []Account{newTestRaccoonAccount(1, "acc-one")}
	taskRepo := newRaccoonTaskRepoStub()
	svc := NewRaccoonTaskService(&raccoonTaskAccountRepoStub{accounts: accounts}, taskRepo, newRaccoonSettingRepoStub(), &OpenAIGatewayService{httpUpstream: upstream}, upstream)
	svc.now = func() time.Time { return time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC) }
	svc.pollInterval = time.Millisecond
	run, err := svc.StartManualRun(context.Background())
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		taskRepo.mu.Lock()
		defer taskRepo.mu.Unlock()
		return taskRepo.runs[run.ID].Status == RaccoonTaskRunStatusCompleted
	}, 5*time.Second, 5*time.Millisecond)
	require.Equal(t, 1, taskRepo.runs[run.ID].Failed)
	require.Equal(t, RaccoonCheckinStateFailed, taskRepo.states["2026-12-20"][1].Status)
}

type failingCalendarUpstream struct {
	raccoonCheckinMockUpstream
}

func (u *failingCalendarUpstream) Do(req *http.Request, proxyURL string, accountID int64, accountConcurrency int) (*http.Response, error) {
	if strings.HasSuffix(req.URL.Path, "/checkin/calendar") {
		return &http.Response{StatusCode: 500, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	}
	return u.raccoonCheckinMockUpstream.Do(req, proxyURL, accountID, accountConcurrency)
}

func TestRaccoonTaskOverviewSummarizesAccounts(t *testing.T) {
	accounts := []Account{newTestRaccoonAccount(1, "one"), newTestRaccoonAccount(2, "two")}
	taskRepo := newRaccoonTaskRepoStub()
	taskRepo.states["2026-12-20"] = map[int64]*RaccoonCheckinState{
		1: {AccountID: 1, Date: "2026-12-20", Status: RaccoonCheckinStateSuccess, ReceiptID: "5"},
	}
	svc := NewRaccoonTaskService(&raccoonTaskAccountRepoStub{accounts: accounts}, taskRepo, newRaccoonSettingRepoStub(), nil, nil)
	svc.now = func() time.Time { return time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC) }
	overview, err := svc.Overview(context.Background())
	require.NoError(t, err)
	require.Equal(t, "2026-12-20", overview.Date)
	require.Equal(t, 2, overview.Summary.Total)
	require.Equal(t, 1, overview.Summary.CheckedIn)
	require.Equal(t, 1, overview.Summary.Unchecked)
	require.Len(t, overview.Accounts, 2)
	require.True(t, overview.Accounts[0].CheckedIn)
	require.False(t, overview.Accounts[1].CheckedIn)
}

func TestRaccoonCheckinDateUsesBeijingTimezone(t *testing.T) {
	// 2026-12-20 16:30 UTC is already 2026-12-21 00:30 in Beijing.
	utc := time.Date(2026, 12, 20, 16, 30, 0, 0, time.UTC)
	require.Equal(t, "2026-12-21", raccoonCheckinDate(utc))
	require.Equal(t, "2026-12-20", raccoonCheckinDate(time.Date(2026, 12, 20, 15, 59, 0, 0, time.UTC)))
}

func TestRaccoonCheckinInvalidCaseIsReported(t *testing.T) {
	upstream := &raccoonCheckinMockUpstream{caseNone: true}
	account := raccoonTestAccount()
	client := newRaccoonTestClient(upstream, account, time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC))
	_, err := client.runCheckin(context.Background(), account.GetCredential("access_token"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "activity case")
}

func TestRaccoonRendererHeadersUseDesktopWorkbenchProfile(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "https://xiaohuanxiong.com/api/web/office/v3/activity_cases/local_turns", nil)
	applyRaccoonRendererHeaders(req)
	require.Equal(t, "raccoon-work", req.Header.Get("X-Client-Name"))
	require.Equal(t, "1.3.9", req.Header.Get("X-Client-Version"))
	require.Equal(t, "desktop-"+raccoonDesktopOS(), req.Header.Get("X-Client-Platform"))
	require.Equal(t, "background", req.Header.Get("X-Client-Page"))
	require.Empty(t, req.Header.Get("X-Client-Channel"))
	require.Empty(t, req.Header.Get("X-Client-Device-ID"))
	require.Empty(t, req.Header.Get(raccoonCallKindHeader))
}

type raccoonUpstreamFunc func(req *http.Request, proxyURL string, accountID int64, accountConcurrency int) (*http.Response, error)

func (f raccoonUpstreamFunc) Do(req *http.Request, proxyURL string, accountID int64, accountConcurrency int) (*http.Response, error) {
	return f(req, proxyURL, accountID, accountConcurrency)
}

func (f raccoonUpstreamFunc) DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return f(req, proxyURL, accountID, accountConcurrency)
}

func TestRaccoonLocalTurnCreateRetriesOnceOnTransientFailure(t *testing.T) {
	var attempts int
	upstream := raccoonUpstreamFunc(func(req *http.Request, proxyURL string, accountID int64, accountConcurrency int) (*http.Response, error) {
		attempts++
		status := http.StatusServiceUnavailable
		if attempts > 1 {
			status = http.StatusOK
		}
		body := `{"biz_code":"OK","code":0,"data":{"activity_code":"2026-winter","session_id":"s","turn_id":"t"}}`
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	account := raccoonTestAccount()
	client := newRaccoonTestClient(upstream, account, time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC))
	_, err := client.localTurn(context.Background(), "token", "", "s", "t")
	require.NoError(t, err)
	require.Equal(t, 2, attempts)

	// complete/status are never retried.
	for _, action := range []string{"complete", "status"} {
		attempts = 0
		upstream := raccoonUpstreamFunc(func(req *http.Request, proxyURL string, accountID int64, accountConcurrency int) (*http.Response, error) {
			attempts++
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		})
		client := newRaccoonTestClient(upstream, account, time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC))
		_, err := client.localTurn(context.Background(), "token", action, "s", "t")
		require.Error(t, err)
		require.Equal(t, 1, attempts, action)
	}
}
