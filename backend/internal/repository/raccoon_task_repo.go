package repository

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

type raccoonTaskRepository struct {
	db *sql.DB
}

func NewRaccoonTaskRepository(db *sql.DB) service.RaccoonTaskRepository {
	return &raccoonTaskRepository{db: db}
}

var _ service.RaccoonTaskRepository = (*raccoonTaskRepository)(nil)

func (r *raccoonTaskRepository) SaveRaccoonCheckinState(ctx context.Context, state *service.RaccoonCheckinState) error {
	if state == nil || state.AccountID <= 0 || state.Date == "" {
		return errors.New("invalid raccoon check-in state")
	}
	var checkedAt any
	if state.CheckedAt != nil {
		checkedAt = *state.CheckedAt
	}
	// Never downgrade an already-successful check-in for the same day, and
	// ignore states for accounts that no longer exist or are not raccoon.
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO raccoon_checkin_states (account_id, checkin_date, status, receipt_id, message, checked_at, updated_at)
		SELECT id, $2::date, $3, $4, $5, $6, NOW()
		  FROM accounts
		 WHERE id = $1 AND platform = 'raccoon' AND deleted_at IS NULL
		ON CONFLICT (account_id, checkin_date) DO UPDATE
		   SET status = EXCLUDED.status,
		       receipt_id = EXCLUDED.receipt_id,
		       message = EXCLUDED.message,
		       checked_at = COALESCE(EXCLUDED.checked_at, raccoon_checkin_states.checked_at),
		       updated_at = NOW()
		 WHERE raccoon_checkin_states.status <> 'success' OR EXCLUDED.status = 'success'`,
		state.AccountID, state.Date, state.Status, state.ReceiptID, state.Message, checkedAt)
	return err
}

func (r *raccoonTaskRepository) ListRaccoonCheckinStates(ctx context.Context, date string) (map[int64]*service.RaccoonCheckinState, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT account_id, checkin_date::text, status, receipt_id, message, checked_at
		  FROM raccoon_checkin_states
		 WHERE checkin_date = $1::date`, date)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make(map[int64]*service.RaccoonCheckinState)
	for rows.Next() {
		var state service.RaccoonCheckinState
		var checkedAt sql.NullTime
		if err := rows.Scan(&state.AccountID, &state.Date, &state.Status, &state.ReceiptID, &state.Message, &checkedAt); err != nil {
			return nil, err
		}
		if checkedAt.Valid {
			t := checkedAt.Time
			state.CheckedAt = &t
		}
		out[state.AccountID] = &state
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *raccoonTaskRepository) createRunTx(ctx context.Context, run *service.RaccoonTaskRun, items []*service.RaccoonTaskRunItem, onConflictSkip bool) (*service.RaccoonTaskRun, bool, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()

	query := `
		INSERT INTO raccoon_task_runs (trigger, checkin_date, status, total, succeeded, skipped, failed, error_message, started_at, finished_at)
		VALUES ($1, $2::date, $3, $4, $5, $6, $7, $8, $9, $10)
		RETURNING id, started_at`
	if onConflictSkip {
		query = `
		INSERT INTO raccoon_task_runs (trigger, checkin_date, status, total, succeeded, skipped, failed, error_message, started_at, finished_at)
		VALUES ($1, $2::date, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT DO NOTHING
		RETURNING id, started_at`
	}
	row := tx.QueryRowContext(ctx, query,
		run.Trigger, run.CheckinDate, run.Status, run.Total, run.Succeeded, run.Skipped, run.Failed,
		run.ErrorMessage, run.StartedAt, nullableTimePtr(run.FinishedAt))
	var id int64
	var startedAt time.Time
	if err := row.Scan(&id, &startedAt); err != nil {
		if onConflictSkip && errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, err
	}
	created := *run
	created.ID = id
	created.StartedAt = startedAt

	if len(items) > 0 {
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO raccoon_task_run_items
				(run_id, account_id, account_name, status, message, receipt_id, started_at, finished_at, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NOW())
			RETURNING id`)
		if err != nil {
			return nil, false, err
		}
		defer func() { _ = stmt.Close() }()
		for _, item := range items {
			var itemID int64
			if err := stmt.QueryRowContext(ctx, id, item.AccountID, item.AccountName, item.Status, item.Message,
				item.ReceiptID, nullableTimePtr(item.StartedAt), nullableTimePtr(item.FinishedAt)).Scan(&itemID); err != nil {
				return nil, false, err
			}
			item.ID = itemID
			item.RunID = id
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	return &created, true, nil
}

func (r *raccoonTaskRepository) CreateRaccoonTaskRun(ctx context.Context, run *service.RaccoonTaskRun, items []*service.RaccoonTaskRunItem) (*service.RaccoonTaskRun, error) {
	created, _, err := r.createRunTx(ctx, run, items, false)
	if err != nil {
		return nil, err
	}
	return created, nil
}

func (r *raccoonTaskRepository) CreateScheduledRaccoonTaskRun(ctx context.Context, run *service.RaccoonTaskRun, items []*service.RaccoonTaskRunItem) (*service.RaccoonTaskRun, bool, error) {
	return r.createRunTx(ctx, run, items, true)
}

func (r *raccoonTaskRepository) HasScheduledRaccoonTaskRun(ctx context.Context, date string) (bool, error) {
	var exists bool
	err := r.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM raccoon_task_runs WHERE trigger = 'scheduled' AND checkin_date = $1::date
		)`, date).Scan(&exists)
	return exists, err
}

func (r *raccoonTaskRepository) MarkRaccoonTaskRunItemRunning(ctx context.Context, runID, accountID int64, startedAt time.Time) error {
	_, err := r.db.ExecContext(ctx, `
		UPDATE raccoon_task_run_items
		   SET status = 'running', started_at = $3
		 WHERE run_id = $1 AND account_id = $2`, runID, accountID, startedAt)
	return err
}

func (r *raccoonTaskRepository) FinishRaccoonTaskRunItem(ctx context.Context, runID, accountID int64, status, message, receiptID string, finishedAt time.Time) error {
	_, err := r.db.ExecContext(ctx, `
		WITH updated AS (
			UPDATE raccoon_task_run_items
			   SET status = $3, message = $4, receipt_id = $5, finished_at = $6
			 WHERE run_id = $1 AND account_id = $2
			RETURNING run_id
		)
		UPDATE raccoon_task_runs r
		   SET succeeded = (SELECT COUNT(*) FROM raccoon_task_run_items WHERE run_id = r.id AND status = 'success'),
		       skipped = (SELECT COUNT(*) FROM raccoon_task_run_items WHERE run_id = r.id AND status = 'skipped'),
		       failed = (SELECT COUNT(*) FROM raccoon_task_run_items WHERE run_id = r.id AND status = 'failed')
		 WHERE r.id IN (SELECT run_id FROM updated)`,
		runID, accountID, status, message, receiptID, finishedAt)
	return err
}

func (r *raccoonTaskRepository) FinishRaccoonTaskRun(ctx context.Context, runID int64, status, errorMessage string, finishedAt time.Time) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	leftover := "任务未完成"
	if errorMessage != "" {
		leftover = errorMessage
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE raccoon_task_run_items
		   SET status = 'failed',
		       message = CASE WHEN message = '' THEN $2 ELSE message END,
		       finished_at = COALESCE(finished_at, $3)
		 WHERE run_id = $1 AND status IN ('pending', 'running')`, runID, leftover, finishedAt); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE raccoon_task_runs r
		   SET status = $2,
		       error_message = $3,
		       finished_at = $4,
		       total = COALESCE((SELECT COUNT(*) FROM raccoon_task_run_items WHERE run_id = r.id), r.total),
		       succeeded = (SELECT COUNT(*) FROM raccoon_task_run_items WHERE run_id = r.id AND status = 'success'),
		       skipped = (SELECT COUNT(*) FROM raccoon_task_run_items WHERE run_id = r.id AND status = 'skipped'),
		       failed = (SELECT COUNT(*) FROM raccoon_task_run_items WHERE run_id = r.id AND status = 'failed')
		 WHERE r.id = $1`, runID, status, errorMessage, finishedAt); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *raccoonTaskRepository) ListRaccoonTaskRuns(ctx context.Context, filter string, limit int) ([]*service.RaccoonTaskRun, error) {
	where := ""
	switch filter {
	case "active":
		where = "WHERE status = 'running'"
	case "completed":
		where = "WHERE status IN ('completed', 'failed')"
	}
	rows, err := r.db.QueryContext(ctx, `
		SELECT id, trigger, checkin_date::text, status, total, succeeded, skipped, failed, error_message, started_at, finished_at
		  FROM raccoon_task_runs
		  `+where+`
		 ORDER BY started_at DESC, id DESC
		 LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]*service.RaccoonTaskRun, 0)
	for rows.Next() {
		run := &service.RaccoonTaskRun{}
		var finishedAt sql.NullTime
		if err := rows.Scan(&run.ID, &run.Trigger, &run.CheckinDate, &run.Status, &run.Total, &run.Succeeded,
			&run.Skipped, &run.Failed, &run.ErrorMessage, &run.StartedAt, &finishedAt); err != nil {
			return nil, err
		}
		if finishedAt.Valid {
			t := finishedAt.Time
			run.FinishedAt = &t
		}
		out = append(out, run)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *raccoonTaskRepository) ListRaccoonTaskRunItems(ctx context.Context, runIDs []int64) (map[int64][]service.RaccoonTaskRunItem, error) {
	out := make(map[int64][]service.RaccoonTaskRunItem)
	if len(runIDs) == 0 {
		return out, nil
	}
	rows, err := r.db.QueryContext(ctx, `
		SELECT id, run_id, account_id, account_name, status, message, receipt_id, started_at, finished_at
		  FROM raccoon_task_run_items
		 WHERE run_id = ANY($1)
		 ORDER BY run_id, id`, pq.Array(runIDs))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		item := &service.RaccoonTaskRunItem{}
		var startedAt, finishedAt sql.NullTime
		if err := rows.Scan(&item.ID, &item.RunID, &item.AccountID, &item.AccountName, &item.Status, &item.Message,
			&item.ReceiptID, &startedAt, &finishedAt); err != nil {
			return nil, err
		}
		if startedAt.Valid {
			t := startedAt.Time
			item.StartedAt = &t
		}
		if finishedAt.Valid {
			t := finishedAt.Time
			item.FinishedAt = &t
		}
		out[item.RunID] = append(out[item.RunID], *item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *raccoonTaskRepository) FailInterruptedRaccoonTaskRuns(ctx context.Context, finishedAt time.Time) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `
		UPDATE raccoon_task_run_items
		   SET status = 'failed',
		       message = CASE WHEN message = '' THEN '服务重启，任务已中断' ELSE message END,
		       finished_at = COALESCE(finished_at, $1)
		 WHERE status IN ('pending', 'running')
		   AND run_id IN (SELECT id FROM raccoon_task_runs WHERE status = 'running')`, finishedAt); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE raccoon_task_runs r
		   SET status = 'failed',
		       error_message = '服务重启，任务已中断',
		       finished_at = $1,
		       total = COALESCE((SELECT COUNT(*) FROM raccoon_task_run_items WHERE run_id = r.id), r.total),
		       succeeded = (SELECT COUNT(*) FROM raccoon_task_run_items WHERE run_id = r.id AND status = 'success'),
		       skipped = (SELECT COUNT(*) FROM raccoon_task_run_items WHERE run_id = r.id AND status = 'skipped'),
		       failed = (SELECT COUNT(*) FROM raccoon_task_run_items WHERE run_id = r.id AND status = 'failed')
		 WHERE r.status = 'running'`, finishedAt); err != nil {
		return err
	}
	return tx.Commit()
}

func nullableTimePtr(value *time.Time) any {
	if value == nil {
		return nil
	}
	return *value
}
