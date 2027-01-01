package service

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/raccoonoauth"
)

const (
	raccoonTaskScheduleSettingKey = "raccoon_task_schedule"
	raccoonTaskDefaultTime        = "09:00"
	raccoonTaskConcurrency        = 8
	raccoonTaskPerAccountTimeout  = 5 * time.Minute
	raccoonTaskScheduleTick       = 30 * time.Second
	raccoonTaskRunLimitDefault    = 10
	raccoonTaskRunLimitMax        = 50
)

const (
	RaccoonTaskTriggerManual    = "manual"
	RaccoonTaskTriggerScheduled = "scheduled"

	RaccoonTaskRunStatusRunning   = "running"
	RaccoonTaskRunStatusCompleted = "completed"
	RaccoonTaskRunStatusFailed    = "failed"

	RaccoonTaskItemStatusPending = "pending"
	RaccoonTaskItemStatusRunning = "running"
	RaccoonTaskItemStatusSuccess = "success"
	RaccoonTaskItemStatusSkipped = "skipped"
	RaccoonTaskItemStatusFailed  = "failed"

	RaccoonCheckinStateSuccess = "success"
	RaccoonCheckinStateFailed  = "failed"
)

var (
	ErrRaccoonTaskRunInProgress = infraerrors.Conflict("RACCOON_TASK_RUN_IN_PROGRESS", "已有小浣熊每日任务正在执行")
	ErrRaccoonTaskNoAccounts    = infraerrors.BadRequest("RACCOON_TASK_NO_ACCOUNTS", "没有可执行的小浣熊账号")
	ErrRaccoonTaskBadSchedule   = infraerrors.BadRequest("RACCOON_TASK_BAD_SCHEDULE", "定时时间格式无效，应为 HH:MM（北京时间）")
)

// RaccoonTaskSchedule is the persisted daily schedule in Beijing time.
type RaccoonTaskSchedule struct {
	Enabled bool   `json:"enabled"`
	Time    string `json:"time"`
}

// RaccoonCheckinState is the persisted daily check-in result for one account.
type RaccoonCheckinState struct {
	AccountID int64      `json:"account_id"`
	Date      string     `json:"date"`
	Status    string     `json:"status"`
	ReceiptID string     `json:"receipt_id"`
	Message   string     `json:"message"`
	CheckedAt *time.Time `json:"checked_at,omitempty"`
}

// RaccoonCheckinBadge is attached to admin account responses for raccoon accounts.
type RaccoonCheckinBadge struct {
	Date      string     `json:"date"`
	CheckedIn bool       `json:"checked_in"`
	Status    string     `json:"status"`
	Message   string     `json:"message,omitempty"`
	ReceiptID string     `json:"receipt_id,omitempty"`
	CheckedAt *time.Time `json:"checked_at,omitempty"`
}

// RaccoonTaskRun is one batch execution (manual or scheduled).
type RaccoonTaskRun struct {
	ID           int64                `json:"id"`
	Trigger      string               `json:"trigger"`
	CheckinDate  string               `json:"checkin_date"`
	Status       string               `json:"status"`
	Total        int                  `json:"total"`
	Succeeded    int                  `json:"succeeded"`
	Skipped      int                  `json:"skipped"`
	Failed       int                  `json:"failed"`
	ErrorMessage string               `json:"error_message,omitempty"`
	StartedAt    time.Time            `json:"started_at"`
	FinishedAt   *time.Time           `json:"finished_at,omitempty"`
	Items        []RaccoonTaskRunItem `json:"items"`
}

// RaccoonTaskRunItem is one account's outcome inside a batch run.
type RaccoonTaskRunItem struct {
	ID          int64      `json:"id"`
	RunID       int64      `json:"run_id"`
	AccountID   int64      `json:"account_id"`
	AccountName string     `json:"account_name"`
	Status      string     `json:"status"`
	Message     string     `json:"message"`
	ReceiptID   string     `json:"receipt_id,omitempty"`
	StartedAt   *time.Time `json:"started_at,omitempty"`
	FinishedAt  *time.Time `json:"finished_at,omitempty"`
}

// RaccoonTaskAccountStatus is the today check-in state shown on the task page.
type RaccoonTaskAccountStatus struct {
	AccountID   int64      `json:"account_id"`
	AccountName string     `json:"account_name"`
	CheckedIn   bool       `json:"checked_in"`
	Status      string     `json:"status"`
	Message     string     `json:"message,omitempty"`
	ReceiptID   string     `json:"receipt_id,omitempty"`
	CheckedAt   *time.Time `json:"checked_at,omitempty"`
}

type RaccoonTaskSummary struct {
	Total     int `json:"total"`
	CheckedIn int `json:"checked_in"`
	Unchecked int `json:"unchecked"`
}

type RaccoonTaskOverview struct {
	Date      string                     `json:"date"`
	Schedule  RaccoonTaskSchedule        `json:"schedule"`
	Accounts  []RaccoonTaskAccountStatus `json:"accounts"`
	Summary   RaccoonTaskSummary         `json:"summary"`
	ActiveRun *RaccoonTaskRun            `json:"active_run,omitempty"`
}

// RaccoonTaskRepository persists check-in states, runs and run items.
type RaccoonTaskRepository interface {
	SaveRaccoonCheckinState(ctx context.Context, state *RaccoonCheckinState) error
	ListRaccoonCheckinStates(ctx context.Context, date string) (map[int64]*RaccoonCheckinState, error)
	CreateRaccoonTaskRun(ctx context.Context, run *RaccoonTaskRun, items []*RaccoonTaskRunItem) (*RaccoonTaskRun, error)
	CreateScheduledRaccoonTaskRun(ctx context.Context, run *RaccoonTaskRun, items []*RaccoonTaskRunItem) (*RaccoonTaskRun, bool, error)
	HasScheduledRaccoonTaskRun(ctx context.Context, date string) (bool, error)
	MarkRaccoonTaskRunItemRunning(ctx context.Context, runID, accountID int64, startedAt time.Time) error
	FinishRaccoonTaskRunItem(ctx context.Context, runID, accountID int64, status, message, receiptID string, finishedAt time.Time) error
	FinishRaccoonTaskRun(ctx context.Context, runID int64, status, errorMessage string, finishedAt time.Time) error
	ListRaccoonTaskRuns(ctx context.Context, filter string, limit int) ([]*RaccoonTaskRun, error)
	ListRaccoonTaskRunItems(ctx context.Context, runIDs []int64) (map[int64][]RaccoonTaskRunItem, error)
	FailInterruptedRaccoonTaskRuns(ctx context.Context, finishedAt time.Time) error
}

type raccoonActiveRun struct {
	id     int64
	cancel context.CancelFunc
	done   chan struct{}
}

// RaccoonTaskService runs the daily activity check-in for all raccoon OAuth
// accounts. Manual runs and the Beijing-time daily schedule share the same
// 8-worker batch pipeline and never execute the same account twice in a batch.
type RaccoonTaskService struct {
	accountRepo      AccountRepository
	repo             RaccoonTaskRepository
	settingRepo      SettingRepository
	gateway          *OpenAIGatewayService
	checkinCooldowns raccoonAuxiliaryCooldowns
	httpUpstream     HTTPUpstream

	now              func() time.Time
	location         *time.Location
	pollInterval     time.Duration
	completionWindow time.Duration

	startMu   sync.Mutex
	activeRun *raccoonActiveRun
	runWG     sync.WaitGroup

	lifecycleMu  sync.Mutex
	cancel       context.CancelFunc
	done         chan struct{}
	stopped      bool
	tickInterval time.Duration
}

func NewRaccoonTaskService(
	accountRepo AccountRepository,
	repo RaccoonTaskRepository,
	settingRepo SettingRepository,
	gateway *OpenAIGatewayService,
	httpUpstream HTTPUpstream,
) *RaccoonTaskService {
	return &RaccoonTaskService{
		accountRepo:      accountRepo,
		repo:             repo,
		settingRepo:      settingRepo,
		gateway:          gateway,
		httpUpstream:     httpUpstream,
		now:              time.Now,
		location:         shanghaiLocation,
		pollInterval:     0, // use the desktop [2s,10s,20s,30s,60s] backoff by default
		completionWindow: 240 * time.Second,
		tickInterval:     raccoonTaskScheduleTick,
	}
}

func (s *RaccoonTaskService) currentTime() time.Time {
	if s != nil && s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *RaccoonTaskService) locationOrShanghai() *time.Location {
	if s != nil && s.location != nil && s.location != time.Local {
		return s.location
	}
	return shanghaiLocation
}

func (s *RaccoonTaskService) checkinDate(now time.Time) string {
	return now.In(s.locationOrShanghai()).Format("2006-01-02")
}

// Start begins the Beijing-time daily scheduler loop.
func (s *RaccoonTaskService) Start() {
	if s == nil {
		return
	}
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.stopped || s.done != nil || s.repo == nil || s.accountRepo == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.done = make(chan struct{})
	go func() {
		defer close(s.done)
		recoverCtx, recoverCancel := context.WithTimeout(ctx, 10*time.Second)
		if err := s.repo.FailInterruptedRaccoonTaskRuns(recoverCtx, s.currentTime()); err != nil && ctx.Err() == nil {
			log.Printf("Raccoon daily task: failed to recover interrupted runs: %v", err)
		}
		recoverCancel()
		interval := s.tickInterval
		if interval <= 0 {
			interval = raccoonTaskScheduleTick
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		s.checkSchedule(ctx)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.checkSchedule(ctx)
			}
		}
	}()
}

func (s *RaccoonTaskService) Stop() {
	if s == nil {
		return
	}
	s.lifecycleMu.Lock()
	s.stopped = true
	cancel, done := s.cancel, s.done
	s.lifecycleMu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
	// Cancel an in-flight batch so shutdown does not leave rows "running".
	s.startMu.Lock()
	active := s.activeRun
	s.startMu.Unlock()
	if active != nil {
		active.cancel()
		finished := make(chan struct{})
		go func() {
			s.runWG.Wait()
			close(finished)
		}()
		select {
		case <-finished:
		case <-time.After(8 * time.Second):
		}
	}
}

func (s *RaccoonTaskService) GetSchedule(ctx context.Context) (RaccoonTaskSchedule, error) {
	def := RaccoonTaskSchedule{Enabled: false, Time: raccoonTaskDefaultTime}
	if s == nil || s.settingRepo == nil {
		return def, nil
	}
	raw, err := s.settingRepo.GetValue(ctx, raccoonTaskScheduleSettingKey)
	if err != nil {
		if errors.Is(err, ErrSettingNotFound) {
			return def, nil
		}
		return def, err
	}
	var cfg RaccoonTaskSchedule
	if json.Unmarshal([]byte(raw), &cfg) != nil {
		return def, nil
	}
	if _, _, ok := raccoonParseClock(cfg.Time); !ok {
		cfg.Time = raccoonTaskDefaultTime
	}
	return cfg, nil
}

func (s *RaccoonTaskService) UpdateSchedule(ctx context.Context, enabled bool, timeStr string) (RaccoonTaskSchedule, error) {
	if _, _, ok := raccoonParseClock(timeStr); !ok {
		return RaccoonTaskSchedule{}, ErrRaccoonTaskBadSchedule
	}
	if s == nil || s.settingRepo == nil {
		return RaccoonTaskSchedule{}, errors.New("raccoon task settings unavailable")
	}
	cfg := RaccoonTaskSchedule{Enabled: enabled, Time: normalizeRaccoonClock(timeStr)}
	payload, err := json.Marshal(cfg)
	if err != nil {
		return RaccoonTaskSchedule{}, err
	}
	if err := s.settingRepo.Set(ctx, raccoonTaskScheduleSettingKey, string(payload)); err != nil {
		return RaccoonTaskSchedule{}, err
	}
	return cfg, nil
}

func normalizeRaccoonClock(value string) string {
	h, m, ok := raccoonParseClock(value)
	if !ok {
		return raccoonTaskDefaultTime
	}
	return formatRaccoonClock(h, m)
}

func formatRaccoonClock(hour, minute int) string {
	return string([]byte{byte('0' + hour/10), byte('0' + hour%10), ':', byte('0' + minute/10), byte('0' + minute%10)})
}

// listEligibleAccounts returns active raccoon OAuth accounts ordered by priority.
func (s *RaccoonTaskService) listEligibleAccounts(ctx context.Context) ([]Account, error) {
	if s == nil || s.accountRepo == nil {
		return nil, errors.New("raccoon task account repository unavailable")
	}
	listCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	all, err := s.accountRepo.ListByPlatform(listCtx, PlatformRaccoon)
	if err != nil {
		return nil, err
	}
	out := make([]Account, 0, len(all))
	for i := range all {
		a := all[i]
		if a.ID <= 0 || a.Type != AccountTypeOAuth || !a.IsActive() {
			continue
		}
		out = append(out, a)
	}
	return out, nil
}

// RaccoonCheckinBadges returns today's check-in states for all raccoon
// accounts, used to annotate the admin account list.
func (s *RaccoonTaskService) RaccoonCheckinBadges(ctx context.Context, now time.Time) (string, map[int64]RaccoonCheckinBadge, error) {
	date := s.checkinDate(now)
	if s == nil || s.repo == nil {
		return date, map[int64]RaccoonCheckinBadge{}, nil
	}
	states, err := s.repo.ListRaccoonCheckinStates(ctx, date)
	if err != nil {
		return date, nil, err
	}
	badges := make(map[int64]RaccoonCheckinBadge, len(states))
	for id, st := range states {
		if st == nil {
			continue
		}
		badges[id] = RaccoonCheckinBadge{
			Date:      date,
			CheckedIn: st.Status == RaccoonCheckinStateSuccess,
			Status:    st.Status,
			Message:   st.Message,
			ReceiptID: st.ReceiptID,
			CheckedAt: st.CheckedAt,
		}
	}
	return date, badges, nil
}

func (s *RaccoonTaskService) Overview(ctx context.Context) (*RaccoonTaskOverview, error) {
	now := s.currentTime()
	date := s.checkinDate(now)
	schedule, err := s.GetSchedule(ctx)
	if err != nil {
		return nil, err
	}
	accounts, err := s.listEligibleAccounts(ctx)
	if err != nil {
		return nil, err
	}
	states, err := s.repo.ListRaccoonCheckinStates(ctx, date)
	if err != nil {
		return nil, err
	}
	out := &RaccoonTaskOverview{Date: date, Schedule: schedule, Accounts: make([]RaccoonTaskAccountStatus, 0, len(accounts))}
	for i := range accounts {
		a := &accounts[i]
		row := RaccoonTaskAccountStatus{AccountID: a.ID, AccountName: a.Name, Status: "unchecked"}
		if st := states[a.ID]; st != nil {
			row.Status = st.Status
			row.Message = st.Message
			row.ReceiptID = st.ReceiptID
			row.CheckedAt = st.CheckedAt
			row.CheckedIn = st.Status == RaccoonCheckinStateSuccess
		}
		if row.CheckedIn {
			out.Summary.CheckedIn++
		} else {
			out.Summary.Unchecked++
		}
		out.Summary.Total++
		out.Accounts = append(out.Accounts, row)
	}
	active, err := s.ListRuns(ctx, "active", 1)
	if err == nil && len(active) > 0 {
		out.ActiveRun = active[0]
	}
	return out, nil
}

func (s *RaccoonTaskService) ListRuns(ctx context.Context, filter string, limit int) ([]*RaccoonTaskRun, error) {
	switch filter {
	case "active", "completed", "all":
	default:
		filter = "all"
	}
	if limit <= 0 {
		limit = raccoonTaskRunLimitDefault
	}
	if limit > raccoonTaskRunLimitMax {
		limit = raccoonTaskRunLimitMax
	}
	runs, err := s.repo.ListRaccoonTaskRuns(ctx, filter, limit)
	if err != nil {
		return nil, err
	}
	if runs == nil {
		runs = []*RaccoonTaskRun{}
	}
	if len(runs) == 0 {
		return runs, nil
	}
	ids := make([]int64, 0, len(runs))
	for _, run := range runs {
		ids = append(ids, run.ID)
	}
	itemsByRun, err := s.repo.ListRaccoonTaskRunItems(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, run := range runs {
		items := itemsByRun[run.ID]
		if items == nil {
			items = []RaccoonTaskRunItem{}
		}
		run.Items = items
	}
	return runs, nil
}

// StartManualRun creates a manual batch run and executes it asynchronously
// with at most 8 concurrent account checks.
func (s *RaccoonTaskService) StartManualRun(ctx context.Context) (*RaccoonTaskRun, error) {
	return s.startRun(ctx, RaccoonTaskTriggerManual, true)
}

// checkSchedule runs today's scheduled batch once when the configured Beijing
// time has passed and no scheduled run exists for today.
func (s *RaccoonTaskService) checkSchedule(ctx context.Context) {
	if s == nil || s.repo == nil {
		return
	}
	cfg, err := s.GetSchedule(ctx)
	if err != nil || !cfg.Enabled {
		return
	}
	now := s.currentTime().In(s.locationOrShanghai())
	hour, minute, ok := raccoonParseClock(cfg.Time)
	if !ok {
		return
	}
	due := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, s.locationOrShanghai())
	if now.Before(due) {
		return
	}
	s.startMu.Lock()
	active := s.activeRun != nil
	s.startMu.Unlock()
	if active {
		return
	}
	date := now.Format("2006-01-02")
	exists, err := s.repo.HasScheduledRaccoonTaskRun(ctx, date)
	if err != nil || exists {
		return
	}
	if _, err := s.startRun(ctx, RaccoonTaskTriggerScheduled, true); err != nil &&
		!errors.Is(err, ErrRaccoonTaskRunInProgress) && !errors.Is(err, ErrRaccoonTaskNoAccounts) && ctx.Err() == nil {
		log.Printf("Raccoon daily task scheduler: %v", err)
	}
}

func (s *RaccoonTaskService) startRun(ctx context.Context, trigger string, returnExisting bool) (*RaccoonTaskRun, error) {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	if s.activeRun != nil {
		return nil, ErrRaccoonTaskRunInProgress
	}
	accounts, err := s.listEligibleAccounts(ctx)
	if err != nil {
		return nil, err
	}
	if len(accounts) == 0 {
		return nil, ErrRaccoonTaskNoAccounts
	}
	now := s.currentTime()
	date := s.checkinDate(now)
	states, err := s.repo.ListRaccoonCheckinStates(ctx, date)
	if err != nil {
		return nil, err
	}
	items := make([]*RaccoonTaskRunItem, 0, len(accounts))
	pending := make([]*Account, 0, len(accounts))
	skipped := 0
	for i := range accounts {
		a := &accounts[i]
		item := &RaccoonTaskRunItem{AccountID: a.ID, AccountName: a.Name, Status: RaccoonTaskItemStatusPending}
		if st := states[a.ID]; st != nil && st.Status == RaccoonCheckinStateSuccess {
			item.Status = RaccoonTaskItemStatusSkipped
			item.Message = "今日已签到，自动跳过"
			item.ReceiptID = st.ReceiptID
			fin := now
			item.FinishedAt = &fin
			skipped++
		} else {
			pending = append(pending, a)
		}
		items = append(items, item)
	}
	run := &RaccoonTaskRun{
		Trigger:     trigger,
		CheckinDate: date,
		Status:      RaccoonTaskRunStatusRunning,
		Total:       len(items),
		Skipped:     skipped,
		StartedAt:   now,
	}
	var created bool
	if trigger == RaccoonTaskTriggerScheduled {
		run, created, err = s.repo.CreateScheduledRaccoonTaskRun(ctx, run, items)
	} else {
		run, err = s.repo.CreateRaccoonTaskRun(ctx, run, items)
		created = err == nil
	}
	if err != nil {
		return nil, err
	}
	if !created || run == nil {
		return nil, nil
	}
	run.Trigger = trigger
	run.CheckinDate = date
	run.Status = RaccoonTaskRunStatusRunning
	response := cloneRaccoonTaskRun(run)
	response.Items = make([]RaccoonTaskRunItem, 0, len(items))
	for _, item := range items {
		response.Items = append(response.Items, *item)
	}

	runCtx, cancel := context.WithCancel(context.Background())
	active := &raccoonActiveRun{id: run.ID, cancel: cancel, done: make(chan struct{})}
	s.activeRun = active
	s.runWG.Add(1)
	go func() {
		defer s.runWG.Done()
		defer close(active.done)
		defer cancel()
		s.executeRun(runCtx, run, pending)
		s.startMu.Lock()
		if s.activeRun == active {
			s.activeRun = nil
		}
		s.startMu.Unlock()
	}()
	return response, nil
}

func cloneRaccoonTaskRun(run *RaccoonTaskRun) *RaccoonTaskRun {
	if run == nil {
		return nil
	}
	copyRun := *run
	if run.FinishedAt != nil {
		finished := *run.FinishedAt
		copyRun.FinishedAt = &finished
	}
	copyRun.Items = []RaccoonTaskRunItem{}
	return &copyRun
}

func (s *RaccoonTaskService) executeRun(runCtx context.Context, run *RaccoonTaskRun, accounts []*Account) {
	jobs := make(chan *Account)
	var wg sync.WaitGroup
	workers := min(raccoonTaskConcurrency, len(accounts))
	for range workers {
		wg.Go(func() {
			for a := range jobs {
				s.executeAccountItem(runCtx, run, a)
			}
		})
	}
	for _, a := range accounts {
		jobs <- a
	}
	close(jobs)
	wg.Wait()

	status := RaccoonTaskRunStatusCompleted
	errMessage := ""
	if runCtx.Err() != nil {
		status = RaccoonTaskRunStatusFailed
		errMessage = "任务已取消"
	}
	finishCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.repo.FinishRaccoonTaskRun(finishCtx, run.ID, status, errMessage, s.currentTime()); err != nil {
		log.Printf("Raccoon daily task: finish run %d failed: %v", run.ID, err)
	}
}

func (s *RaccoonTaskService) executeAccountItem(runCtx context.Context, run *RaccoonTaskRun, a *Account) {
	now := s.currentTime()
	writeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	err := s.repo.MarkRaccoonTaskRunItemRunning(writeCtx, run.ID, a.ID, now)
	cancel()
	if err != nil {
		return
	}

	var itemStatus, message, receiptID string
	var checkedServerSide bool
	switch {
	case runCtx.Err() != nil:
		itemStatus, message = RaccoonTaskItemStatusFailed, "任务已取消"
	default:
		itemStatus, message, receiptID, checkedServerSide = s.processAccount(runCtx, a, run.CheckinDate)
	}
	finished := s.currentTime()
	stateCtx, stateCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer stateCancel()
	if err := s.repo.FinishRaccoonTaskRunItem(stateCtx, run.ID, a.ID, itemStatus, message, receiptID, finished); err != nil {
		log.Printf("Raccoon daily task: finish item run=%d account=%d failed: %v", run.ID, a.ID, err)
	}
	switch itemStatus {
	case RaccoonTaskItemStatusSuccess:
		_ = s.repo.SaveRaccoonCheckinState(stateCtx, &RaccoonCheckinState{
			AccountID: a.ID, Date: run.CheckinDate, Status: RaccoonCheckinStateSuccess,
			ReceiptID: receiptID, Message: message, CheckedAt: &finished,
		})
	case RaccoonTaskItemStatusSkipped:
		if checkedServerSide {
			_ = s.repo.SaveRaccoonCheckinState(stateCtx, &RaccoonCheckinState{
				AccountID: a.ID, Date: run.CheckinDate, Status: RaccoonCheckinStateSuccess,
				Message: message, CheckedAt: &finished,
			})
		}
	case RaccoonTaskItemStatusFailed:
		_ = s.repo.SaveRaccoonCheckinState(stateCtx, &RaccoonCheckinState{
			AccountID: a.ID, Date: run.CheckinDate, Status: RaccoonCheckinStateFailed,
			Message: message,
		})
	}
}

func (s *RaccoonTaskService) processAccount(runCtx context.Context, a *Account, date string) (itemStatus, message, receiptID string, checkedServerSide bool) {
	itemCtx, cancel := context.WithTimeout(runCtx, raccoonTaskPerAccountTimeout)
	defer cancel()
	attempt, token, err := s.credentialForCheckin(itemCtx, a)
	if err != nil {
		if errors.Is(err, raccoonoauth.ErrAccountRestricted) {
			return RaccoonTaskItemStatusFailed, "账号已被上游限制（200109）", "", false
		}
		if errors.Is(err, raccoonoauth.ErrRateLimited) {
			return RaccoonTaskItemStatusFailed, "凭证验证暂时被限流，请稍后重试", "", false
		}
		if raccoonStatusForbidden(err) {
			return RaccoonTaskItemStatusFailed, "上游拒绝本次凭证验证（HTTP 403）", "", false
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return RaccoonTaskItemStatusFailed, "任务已取消或超时", "", false
		}
		return RaccoonTaskItemStatusFailed, "账号凭证不可用或需要重新登录", "", false
	}
	if s.checkinCooldowns.active(raccoonAuxiliaryScope(attempt, "checkin"), time.Now()) {
		return RaccoonTaskItemStatusFailed, "签到请求暂时被限流，请稍后重试", "", false
	}
	client := s.newCheckinClient(attempt)
	result, err := client.runCheckin(itemCtx, token)
	if err != nil {
		if rejection, ok := err.(*raccoonCheckinRejection); ok {
			return RaccoonTaskItemStatusFailed, s.handleCheckinRejection(itemCtx, attempt, rejection), "", false
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return RaccoonTaskItemStatusFailed, "任务已取消或超时", "", false
		}
		return RaccoonTaskItemStatusFailed, "签到失败：" + safeRaccoonTaskError(err), "", false
	}
	if result == nil {
		return RaccoonTaskItemStatusFailed, "上游返回空结果", "", false
	}
	switch result.Status {
	case "first_success":
		return RaccoonTaskItemStatusSuccess, "签到成功", result.ReceiptID, true
	case "already_done":
		return RaccoonTaskItemStatusSkipped, "今日已签到，自动跳过", "", true
	case "ineligible":
		// The activity may have been checked in elsewhere between calendar
		// check and completion; verify once before reporting failure.
		status, calErr := client.calendarTodayStatus(itemCtx, token, date)
		if rejection, ok := calErr.(*raccoonCheckinRejection); ok {
			return RaccoonTaskItemStatusFailed, s.handleCheckinRejection(itemCtx, attempt, rejection), "", false
		}
		if calErr == nil && raccoonIsCheckedInStatus(status) {
			return RaccoonTaskItemStatusSkipped, "今日已签到，自动跳过", "", true
		}
		return RaccoonTaskItemStatusFailed, "上游判定本次签到不符合条件（可能今日已签到或账号不满足活动要求）", "", false
	default:
		return RaccoonTaskItemStatusFailed, "上游尚未确认签到结果，请稍后重试", "", false
	}
}

func (s *RaccoonTaskService) handleCheckinRejection(ctx context.Context, account *Account, rejection *raccoonCheckinRejection) string {
	if errors.Is(rejection, errRaccoonUpstreamForbidden) {
		return "上游拒绝本次签到请求（HTTP 403）"
	}
	gateway := s.gateway
	if gateway == nil {
		gateway = &OpenAIGatewayService{accountRepo: s.accountRepo}
	}
	headers := http.Header{"Retry-After": {rejection.retryAfter}}
	message := "签到请求暂时被限流，请稍后重试"
	var err error
	if errors.Is(rejection, raccoonoauth.ErrAccountRestricted) {
		message = "账号已被上游限制（200109）"
		_, err = gateway.cooldownRaccoonRestriction(ctx, account, headers)
	} else {
		s.checkinCooldowns.record(ctx, gateway, account, raccoonAuxiliaryScope(account, "checkin"), headers)
	}
	if err != nil {
		log.Printf("Raccoon daily task: failed to persist cooldown for account %d", account.ID)
	}
	return message
}

func safeRaccoonTaskError(err error) string {
	if err == nil {
		return ""
	}
	message := err.Error()
	if len(message) > 200 {
		message = message[:200]
	}
	return message
}

func (s *RaccoonTaskService) credentialForCheckin(ctx context.Context, a *Account) (*Account, string, error) {
	if a == nil || !a.IsRaccoon() || a.Type != AccountTypeOAuth {
		return nil, "", raccoonoauth.ErrLoginRequired
	}
	if a.IsRateLimited() {
		if raccoonRestrictionPending(a) {
			return nil, "", raccoonoauth.ErrAccountRestricted
		}
		return nil, "", raccoonoauth.ErrRateLimited
	}
	if s.gateway != nil {
		attempt, token, err := s.gateway.raccoonDispatchCredential(ctx, a, "")
		if err == nil {
			return attempt, token, nil
		}
		if errors.Is(err, raccoonoauth.ErrAccountRestricted) || errors.Is(err, raccoonoauth.ErrRateLimited) || raccoonStatusForbidden(err) {
			return nil, "", err
		}
		// Paused/unschedulable accounts are excluded from gateway traffic, but a
		// still-valid bearer can perform the daily check-in.
		if creds, perr := raccoonoauth.ParseCredentials(a.GetCredential("access_token"), a.GetCredential("refresh_token"), time.Now()); perr == nil && creds.AccessToken != "" && !creds.NeedsRefresh(time.Now()) {
			if raccoonRestrictionPending(a) {
				return nil, "", raccoonoauth.ErrAccountRestricted
			}
			return snapshotOAuthRefreshAccount(a), creds.AccessToken, nil
		}
		return nil, "", err
	}
	if raccoonRestrictionPending(a) {
		return nil, "", raccoonoauth.ErrAccountRestricted
	}
	creds, err := raccoonoauth.ParseCredentials(a.GetCredential("access_token"), a.GetCredential("refresh_token"), time.Now())
	if err != nil || creds.AccessToken == "" || creds.NeedsRefresh(time.Now()) {
		return nil, "", raccoonoauth.ErrLoginRequired
	}
	return a, creds.AccessToken, nil
}

func (s *RaccoonTaskService) upstream() HTTPUpstream {
	if s.httpUpstream != nil {
		return s.httpUpstream
	}
	if s.gateway != nil {
		return s.gateway.httpUpstream
	}
	return nil
}

func (s *RaccoonTaskService) newCheckinClient(account *Account) *raccoonClient {
	client := newRaccoonCheckinClient(s.upstream(), account)
	if s.pollInterval > 0 {
		client.pollInterval = s.pollInterval
	}
	if s.completionWindow > 0 {
		client.completionWindow = s.completionWindow
	}
	if s.now != nil {
		client.now = s.now
	}
	return client
}

// ProvideRaccoonTaskService creates and starts the daily task service.
func ProvideRaccoonTaskService(
	accountRepo AccountRepository,
	repo RaccoonTaskRepository,
	settingRepo SettingRepository,
	gateway *OpenAIGatewayService,
	httpUpstream HTTPUpstream,
) *RaccoonTaskService {
	svc := NewRaccoonTaskService(accountRepo, repo, settingRepo, gateway, httpUpstream)
	svc.Start()
	return svc
}
