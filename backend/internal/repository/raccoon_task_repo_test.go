//go:build unit

package repository

import (
	"context"
	"database/sql"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestRaccoonTaskRepositorySaveCheckinStateUsesAccountGuardSQL(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	repo := NewRaccoonTaskRepository(db)
	now := time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)

	mock.ExpectExec(`INSERT INTO raccoon_checkin_states`).
		WithArgs(int64(42), "2026-12-20", "success", "777", "签到成功", now).
		WillReturnResult(sqlmock.NewResult(1, 1))
	err = repo.SaveRaccoonCheckinState(context.Background(), &service.RaccoonCheckinState{
		AccountID: 42, Date: "2026-12-20", Status: "success", ReceiptID: "777", Message: "签到成功", CheckedAt: &now,
	})
	require.NoError(t, err)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestRaccoonTaskRepositoryListCheckinStates(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	repo := NewRaccoonTaskRepository(db)
	checked := time.Date(2026, 12, 20, 2, 0, 0, 0, time.UTC)
	rows := sqlmock.NewRows([]string{"account_id", "checkin_date", "status", "receipt_id", "message", "checked_at"}).
		AddRow(int64(1), "2026-12-20", "success", "11", "签到成功", checked).
		AddRow(int64(2), "2026-12-20", "failed", "", "签到失败", sql.NullTime{})
	mock.ExpectQuery(`SELECT account_id, checkin_date::text, status, receipt_id, message, checked_at`).
		WithArgs("2026-12-20").
		WillReturnRows(rows)
	states, err := repo.ListRaccoonCheckinStates(context.Background(), "2026-12-20")
	require.NoError(t, err)
	require.Len(t, states, 2)
	require.Equal(t, "success", states[1].Status)
	require.Equal(t, "11", states[1].ReceiptID)
	require.NotNil(t, states[1].CheckedAt)
	require.Equal(t, "failed", states[2].Status)
	require.Nil(t, states[2].CheckedAt)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestRaccoonTaskRepositoryCreateRunAndItemsAtomic(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	repo := NewRaccoonTaskRepository(db)
	started := time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)
	mock.ExpectBegin()
	mock.ExpectQuery(`INSERT INTO raccoon_task_runs`).
		WithArgs("manual", "2026-12-20", "running", 2, 0, 1, 0, "", started, nil).
		WillReturnRows(sqlmock.NewRows([]string{"id", "started_at"}).AddRow(int64(9), started))
	mock.ExpectPrepare(`INSERT INTO raccoon_task_run_items`)
	mock.ExpectQuery(`INSERT INTO raccoon_task_run_items`).
		WithArgs(int64(9), int64(1), "acc-one", "skipped", "今日已签到，自动跳过", "", nil, started).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(int64(100)))
	mock.ExpectQuery(`INSERT INTO raccoon_task_run_items`).
		WithArgs(int64(9), int64(2), "acc-two", "pending", "", "", nil, nil).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(int64(101)))
	mock.ExpectCommit()

	run := &service.RaccoonTaskRun{Trigger: "manual", CheckinDate: "2026-12-20", Status: "running", Total: 2, Skipped: 1, StartedAt: started}
	items := []*service.RaccoonTaskRunItem{
		{AccountID: 1, AccountName: "acc-one", Status: "skipped", Message: "今日已签到，自动跳过", FinishedAt: &started},
		{AccountID: 2, AccountName: "acc-two", Status: "pending"},
	}
	created, err := repo.CreateRaccoonTaskRun(context.Background(), run, items)
	require.NoError(t, err)
	require.Equal(t, int64(9), created.ID)
	require.Equal(t, int64(100), items[0].ID)
	require.Equal(t, int64(101), items[1].ID)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestRaccoonTaskRepositoryScheduledRunUniqueConflictReturnsNil(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	repo := NewRaccoonTaskRepository(db)
	started := time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)
	mock.ExpectBegin()
	mock.ExpectQuery(`ON CONFLICT DO NOTHING`).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectRollback()
	created, ok, err := repo.CreateScheduledRaccoonTaskRun(context.Background(), &service.RaccoonTaskRun{
		Trigger: "scheduled", CheckinDate: "2026-12-20", Status: "running", StartedAt: started,
	}, nil)
	require.NoError(t, err)
	require.False(t, ok)
	require.Nil(t, created)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestRaccoonTaskRepositoryListRunsFiltersAndLoadsItems(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	repo := NewRaccoonTaskRepository(db)
	started := time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)
	finished := started.Add(time.Minute)
	mock.ExpectQuery(`WHERE status = 'running'`).
		WithArgs(5).
		WillReturnRows(sqlmock.NewRows([]string{"id", "trigger", "checkin_date", "status", "total", "succeeded", "skipped", "failed", "error_message", "started_at", "finished_at"}).
			AddRow(int64(3), "manual", "2026-12-20", "running", 2, 1, 0, 0, "", started, sql.NullTime{}))
	mock.ExpectQuery(`FROM raccoon_task_run_items`).
		WithArgs(sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"id", "run_id", "account_id", "account_name", "status", "message", "receipt_id", "started_at", "finished_at"}).
			AddRow(int64(1), int64(3), int64(7), "acc", "success", "签到成功", "r1", started, sql.NullTime{Time: finished, Valid: true}))

	runs, err := repo.ListRaccoonTaskRuns(context.Background(), "active", 5)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	require.Equal(t, "manual", runs[0].Trigger)
	items, err := repo.ListRaccoonTaskRunItems(context.Background(), []int64{3})
	require.NoError(t, err)
	require.Len(t, items[3], 1)
	require.Equal(t, "success", items[3][0].Status)
	require.NotNil(t, items[3][0].FinishedAt)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestRaccoonTaskRepositoryFinishRunMarksLeftoversFailed(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	repo := NewRaccoonTaskRepository(db)
	finished := time.Date(2026, 12, 20, 1, 5, 0, 0, time.UTC)
	mock.ExpectBegin()
	mock.ExpectExec(`UPDATE raccoon_task_run_items`).
		WithArgs(int64(9), "任务已取消", finished).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`UPDATE raccoon_task_runs r`).
		WithArgs(int64(9), "failed", "任务已取消", finished).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	require.NoError(t, repo.FinishRaccoonTaskRun(context.Background(), 9, "failed", "任务已取消", finished))
	require.NoError(t, mock.ExpectationsWereMet())
}
