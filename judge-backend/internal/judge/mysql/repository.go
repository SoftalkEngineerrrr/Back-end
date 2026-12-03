package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/SoftalkEngineerrrr/Back-end/internal/judge"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// Repository 实现 judge.JudgeRepository（对应 §5.3.12-5.3.14）。
type Repository struct {
	db *sqlx.DB
}

// NewRepository 创建 judge MySQL 仓储。
func NewRepository(db *sqlx.DB) *Repository {
	return &Repository{db: db}
}

func (r *Repository) ClaimAttempt(ctx context.Context, tx *sqlx.Tx, attemptID uint64, workerID, tokenHash string, dbNow, leaseUntil time.Time) (*judge.ClaimedAttemptContext, error) {
	// 按固定锁序锁定 submission -> judge_attempt（对应 §4.8.1、S02）
	const lockQ = `
		SELECT
			s.id AS submission_id, s.problem_version_id, s.language, s.source_code,
			s.version_content_hash, s.environment_digest, s.active_attempt_id,
			ja.status AS attempt_status,
			pv.checker_type, pv.time_limit_ms, pv.wall_limit_ms, pv.memory_limit_kb, pv.output_limit_bytes
		FROM judge_attempt ja
		JOIN submission s ON s.id = ja.submission_id
		JOIN problem_version pv ON pv.id = s.problem_version_id
		WHERE ja.id = ?
		FOR UPDATE`
	var row struct {
		SubmissionID       uint64                 `db:"submission_id"`
		ProblemVersionID   uint64                 `db:"problem_version_id"`
		Language           protocol.Language      `db:"language"`
		SourceCode         string                 `db:"source_code"`
		VersionContentHash string                 `db:"version_content_hash"`
		EnvironmentDigest  string                 `db:"environment_digest"`
		ActiveAttemptID    *uint64                `db:"active_attempt_id"`
		AttemptStatus      protocol.AttemptStatus `db:"attempt_status"`
		CheckerType        protocol.CheckerType   `db:"checker_type"`
		TimeLimitMS        uint32                 `db:"time_limit_ms"`
		WallLimitMS        uint32                 `db:"wall_limit_ms"`
		MemoryLimitKB      uint32                 `db:"memory_limit_kb"`
		OutputLimitBytes   uint32                 `db:"output_limit_bytes"`
	}
	if err := tx.GetContext(ctx, &row, lockQ, attemptID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, protocol.ErrNotFound
		}
		return nil, err
	}
	if row.ActiveAttemptID == nil || *row.ActiveAttemptID != attemptID || row.AttemptStatus != protocol.AttemptCreated {
		return nil, protocol.ErrInvalidTransition
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE judge_attempt
		SET status = 'LEASED', phase = 'PREPARING', worker_id = ?, lease_token_hash = ?, lease_until = ?, started_at = ?
		WHERE id = ? AND status = 'CREATED'`,
		workerID, tokenHash, leaseUntil, dbNow, attemptID)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, protocol.ErrConflict
	}
	if _, err := tx.ExecContext(ctx, `UPDATE submission SET status = 'RUNNING', updated_at = ? WHERE id = ? AND active_attempt_id = ?`,
		dbNow, row.SubmissionID, attemptID); err != nil {
		return nil, err
	}

	const tcQ = `SELECT id, ordinal, is_sample, input_hash, expected_hash, input_bytes, expected_bytes
		FROM test_case WHERE problem_version_id = ? ORDER BY ordinal ASC`
	var tcs []struct {
		ID            uint64 `db:"id"`
		Ordinal       uint16 `db:"ordinal"`
		IsSample      bool   `db:"is_sample"`
		InputHash     string `db:"input_hash"`
		ExpectedHash  string `db:"expected_hash"`
		InputBytes    uint32 `db:"input_bytes"`
		ExpectedBytes uint32 `db:"expected_bytes"`
	}
	if err := tx.SelectContext(ctx, &tcs, tcQ, row.ProblemVersionID); err != nil {
		return nil, err
	}
	metas := make([]protocol.TestCaseMeta, 0, len(tcs))
	for _, tc := range tcs {
		metas = append(metas, protocol.TestCaseMeta{
			TestCaseID:    strconv.FormatUint(tc.ID, 10),
			Ordinal:       tc.Ordinal,
			IsSample:      tc.IsSample,
			InputHash:     tc.InputHash,
			ExpectedHash:  tc.ExpectedHash,
			InputBytes:    tc.InputBytes,
			ExpectedBytes: tc.ExpectedBytes,
		})
	}

	return &judge.ClaimedAttemptContext{
		AttemptID:          attemptID,
		SubmissionID:       row.SubmissionID,
		ProblemVersionID:   row.ProblemVersionID,
		Language:           row.Language,
		SourceCode:         row.SourceCode,
		VersionContentHash: row.VersionContentHash,
		EnvironmentDigest:  row.EnvironmentDigest,
		CheckerType:        row.CheckerType,
		Limits: protocol.ExecutionLimits{
			TimeLimitMS:      row.TimeLimitMS,
			WallLimitMS:      row.WallLimitMS,
			MemoryLimitKB:    row.MemoryLimitKB,
			OutputLimitBytes: row.OutputLimitBytes,
		},
		TestCases: metas,
	}, nil
}

func (r *Repository) ExtendLease(ctx context.Context, attemptID uint64, tokenHash string, dbNow, newUntil time.Time) (bool, error) {
	const q = `
		UPDATE judge_attempt ja
		JOIN submission s ON s.id = ja.submission_id AND s.active_attempt_id = ja.id
		SET ja.lease_until = ?
		WHERE ja.id = ? AND ja.status = 'LEASED' AND ja.lease_token_hash = ? AND ja.lease_until > ?`
	res, err := r.db.ExecContext(ctx, q, newUntil, attemptID, tokenHash, dbNow)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (r *Repository) UpdatePhase(ctx context.Context, attemptID uint64, tokenHash string, phase protocol.JudgePhase, dbNow time.Time) (bool, error) {
	const q = `
		UPDATE judge_attempt ja
		JOIN submission s ON s.id = ja.submission_id AND s.active_attempt_id = ja.id
		SET ja.phase = ?
		WHERE ja.id = ? AND ja.status = 'LEASED' AND ja.lease_token_hash = ? AND ja.lease_until > ?`
	res, err := r.db.ExecContext(ctx, q, phase, attemptID, tokenHash, dbNow)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (r *Repository) AuthorizeAndGetArtifact(ctx context.Context, attemptID, testCaseID uint64, kind protocol.ArtifactKind, tokenHash string, dbNow time.Time) (*judge.ArtifactAccessMeta, error) {
	col := "tc.input_key"
	if kind == protocol.ArtifactExpected {
		col = "tc.expected_key"
	}
	q := fmt.Sprintf(`
		SELECT %s AS object_key
		FROM judge_attempt ja
		JOIN submission s ON s.id = ja.submission_id AND s.active_attempt_id = ja.id
		JOIN test_case tc ON tc.problem_version_id = s.problem_version_id AND tc.id = ?
		WHERE ja.id = ? AND ja.status = 'LEASED' AND ja.lease_token_hash = ? AND ja.lease_until > ?
		LIMIT 1`, col)
	var key string
	if err := r.db.GetContext(ctx, &key, q, testCaseID, attemptID, tokenHash, dbNow); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, protocol.ErrStaleLease
		}
		return nil, err
	}
	return &judge.ArtifactAccessMeta{ObjectKey: key}, nil
}

func (r *Repository) LockForReport(ctx context.Context, tx *sqlx.Tx, attemptID uint64) (*judge.AttemptStatusSnapshot, error) {
	// 严格按锁序先锁 submission 再锁 judge_attempt（对应 §4.8.1）
	var subID uint64
	if err := tx.GetContext(ctx, &subID, `SELECT submission_id FROM judge_attempt WHERE id = ?`, attemptID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, protocol.ErrNotFound
		}
		return nil, err
	}
	const q = `
		SELECT
			s.id AS submission_id, s.context_type, s.problem_version_id, s.version_content_hash,
			s.status AS submission_status, s.active_attempt_id,
			ja.status AS attempt_status, ja.lease_token_hash, ja.lease_until, ja.report_hash
		FROM submission s
		JOIN judge_attempt ja ON ja.submission_id = s.id AND ja.id = ?
		WHERE s.id = ?
		FOR UPDATE`
	var row struct {
		SubmissionID       uint64                    `db:"submission_id"`
		ContextType        protocol.ContextType      `db:"context_type"`
		ProblemVersionID   uint64                    `db:"problem_version_id"`
		VersionContentHash string                    `db:"version_content_hash"`
		SubmissionStatus   protocol.SubmissionStatus `db:"submission_status"`
		ActiveAttemptID    *uint64                   `db:"active_attempt_id"`
		AttemptStatus      protocol.AttemptStatus    `db:"attempt_status"`
		LeaseTokenHash     *string                   `db:"lease_token_hash"`
		LeaseUntil         *time.Time                `db:"lease_until"`
		ReportHash         *string                   `db:"report_hash"`
	}
	if err := tx.GetContext(ctx, &row, q, attemptID, subID); err != nil {
		return nil, err
	}
	isActive := row.ActiveAttemptID != nil && *row.ActiveAttemptID == attemptID
	return &judge.AttemptStatusSnapshot{
		AttemptID:          attemptID,
		SubmissionID:       row.SubmissionID,
		ContextType:        row.ContextType,
		ProblemVersionID:   row.ProblemVersionID,
		VersionContentHash: row.VersionContentHash,
		IsActiveAttempt:    isActive,
		AttemptStatus:      row.AttemptStatus,
		SubmissionStatus:   row.SubmissionStatus,
		LeaseTokenHash:     row.LeaseTokenHash,
		LeaseUntil:         row.LeaseUntil,
		ReportHash:         row.ReportHash,
	}, nil
}

func (r *Repository) SaveCaseResultsAndFinish(ctx context.Context, tx *sqlx.Tx, snap *judge.AttemptStatusSnapshot, req protocol.ResultReportRequest, dbNow time.Time) error {
	for _, cr := range req.CaseResults {
		tcID, err := strconv.ParseUint(cr.TestCaseID, 10, 64)
		if err != nil {
			return protocol.ErrValidation
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO case_result
				(judge_attempt_id, test_case_id, verdict, cpu_ms, wall_ms, memory_kb, exit_code, term_signal, output_hash, sample_output_preview)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			snap.AttemptID, tcID, cr.Verdict, cr.CPUMS, cr.WallMS, cr.MemoryKB, cr.ExitCode, cr.TermSignal, cr.OutputHash, cr.SampleOutputPreview); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE judge_attempt
		SET status = 'SUCCEEDED', phase = 'REPORTING', verdict = ?, report_hash = ?, compile_log = ?, finished_at = ?
		WHERE id = ? AND status = 'LEASED'`,
		req.Verdict, req.ReportHash, req.CompileLog, dbNow, snap.AttemptID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `
		UPDATE submission
		SET status = 'FINISHED', final_verdict = ?, finished_at = ?, updated_at = ?
		WHERE id = ? AND active_attempt_id = ?`,
		req.Verdict, dbNow, dbNow, snap.SubmissionID, snap.AttemptID)
	return err
}

func (r *Repository) MarkInfraFailedAndScheduleRetry(ctx context.Context, tx *sqlx.Tx, snap *judge.AttemptStatusSnapshot, code string, dbNow time.Time, maxAutoRetries uint8) (bool, error) {
	newAttStatus := protocol.AttemptInfraFailed
	if code == "LEASE_EXPIRED" {
		newAttStatus = protocol.AttemptExpired
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE judge_attempt SET status = ?, infra_error_code = ?, finished_at = ? WHERE id = ? AND status = 'LEASED'`,
		newAttStatus, code, dbNow, snap.AttemptID); err != nil {
		return false, err
	}
	var retryCount uint8
	if err := tx.GetContext(ctx, &retryCount, `SELECT retry_count FROM submission WHERE id = ?`, snap.SubmissionID); err != nil {
		return false, err
	}
	if retryCount < maxAutoRetries {
		// 退避 5 秒、15 秒（对应 §4.8）
		backoff := 5 * time.Second
		if retryCount == 1 {
			backoff = 15 * time.Second
		}
		retryAt := dbNow.Add(backoff)
		if _, err := tx.ExecContext(ctx, `
			UPDATE submission
			SET status = 'RETRY_WAIT', retry_count = retry_count + 1, retry_at = ?, updated_at = ?
			WHERE id = ? AND active_attempt_id = ?`,
			retryAt, dbNow, snap.SubmissionID, snap.AttemptID); err != nil {
			return false, err
		}
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE submission
		SET status = 'FAILED', final_verdict = 'SYSTEM_ERROR', finished_at = ?, updated_at = ?
		WHERE id = ? AND active_attempt_id = ?`,
		dbNow, dbNow, snap.SubmissionID, snap.AttemptID); err != nil {
		return false, err
	}
	return true, nil
}

func (r *Repository) FindExpiredActiveCandidateIDs(ctx context.Context, dbNow time.Time, limit int) ([]uint64, error) {
	const q = `
		SELECT ja.id
		FROM judge_attempt ja
		JOIN submission s ON s.active_attempt_id = ja.id
		WHERE ja.status = 'LEASED' AND ja.lease_until <= ?
		ORDER BY ja.lease_until ASC
		LIMIT ?`
	var ids []uint64
	err := r.db.SelectContext(ctx, &ids, q, dbNow, limit)
	return ids, err
}

func (r *Repository) FindDueRetrySubmissionIDs(ctx context.Context, dbNow time.Time, limit int) ([]uint64, error) {
	const q = `SELECT id FROM submission WHERE status = 'RETRY_WAIT' AND retry_at <= ? ORDER BY retry_at ASC LIMIT ?`
	var ids []uint64
	err := r.db.SelectContext(ctx, &ids, q, dbNow, limit)
	return ids, err
}

func (r *Repository) FindStaleCreatedAttemptIDs(ctx context.Context, threshold time.Time, limit int) ([]uint64, error) {
	const q = `
		SELECT ja.id
		FROM judge_attempt ja
		JOIN submission s ON s.active_attempt_id = ja.id
		WHERE ja.status = 'CREATED' AND ja.last_dispatch_at <= ?
		ORDER BY ja.last_dispatch_at ASC
		LIMIT ?`
	var ids []uint64
	err := r.db.SelectContext(ctx, &ids, q, threshold, limit)
	return ids, err
}

func (r *Repository) CreateRetryAttemptAndOutbox(ctx context.Context, tx *sqlx.Tx, submissionID uint64, dbNow time.Time) (uint64, error) {
	var status protocol.SubmissionStatus
	if err := tx.GetContext(ctx, &status, `SELECT status FROM submission WHERE id = ? FOR UPDATE`, submissionID); err != nil {
		return 0, err
	}
	if status != protocol.SubmissionRetryWait {
		return 0, nil
	}
	var maxNo uint32
	if err := tx.GetContext(ctx, &maxNo, `SELECT COALESCE(MAX(attempt_no), 0) FROM judge_attempt WHERE submission_id = ?`, submissionID); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO judge_attempt (submission_id, attempt_no, status, created_at, last_dispatch_at)
		VALUES (?, ?, 'CREATED', ?, ?)`, submissionID, maxNo+1, dbNow, dbNow)
	if err != nil {
		return 0, err
	}
	attID, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	newID := uint64(attID)
	if _, err := tx.ExecContext(ctx, `UPDATE submission SET status = 'QUEUED', active_attempt_id = ?, retry_at = NULL, updated_at = ? WHERE id = ?`,
		newID, dbNow, submissionID); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO outbox_event (judge_attempt_id, event_type, schema_version, status, publish_attempts, next_publish_at, created_at)
		VALUES (?, 'JUDGE_REQUESTED', 1, 'PENDING', 0, ?, ?)`, newID, dbNow, dbNow); err != nil {
		return 0, err
	}
	return newID, nil
}

func (r *Repository) RepublishOutboxForAttempt(ctx context.Context, tx *sqlx.Tx, attemptID uint64, dbNow time.Time) error {
	var status protocol.AttemptStatus
	if err := tx.GetContext(ctx, &status, `SELECT status FROM judge_attempt WHERE id = ? FOR UPDATE`, attemptID); err != nil {
		return err
	}
	if status != protocol.AttemptCreated {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE judge_attempt SET last_dispatch_at = ? WHERE id = ?`, dbNow, attemptID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO outbox_event (judge_attempt_id, event_type, schema_version, status, publish_attempts, next_publish_at, created_at)
		VALUES (?, 'JUDGE_REQUESTED', 1, 'PENDING', 0, ?, ?)`, attemptID, dbNow, dbNow)
	return err
}

func (r *Repository) ListTasks(ctx context.Context, filter judge.TaskFilter) ([]judge.AdminTaskSummary, int64, error) {
	where := "WHERE 1=1"
	args := make([]any, 0, 3)
	if filter.Status != nil && *filter.Status != "" {
		where += " AND s.status = ?"
		args = append(args, *filter.Status)
	}
	offset := (filter.Page - 1) * filter.Size
	var total int64
	if err := r.db.GetContext(ctx, &total, `SELECT COUNT(*) FROM submission s `+where, args...); err != nil {
		return nil, 0, err
	}
	q := `
		SELECT s.id, p.title AS problem_title, s.user_id, s.context_type, s.status, s.final_verdict, s.retry_count,
			s.active_attempt_id, COALESCE(ja.attempt_no, 1) AS attempt_no, ja.status AS attempt_status,
			ja.phase, ja.worker_id, ja.lease_until, ja.infra_error_code, s.accepted_at, s.updated_at
		FROM submission s
		JOIN problem_version pv ON pv.id = s.problem_version_id
		JOIN problem p ON p.id = pv.problem_id
		LEFT JOIN judge_attempt ja ON ja.id = s.active_attempt_id ` + where + `
		ORDER BY s.id DESC LIMIT ? OFFSET ?`
	listArgs := append(append([]any{}, args...), filter.Size, offset)
	var rows []struct {
		ID             uint64                    `db:"id"`
		ProblemTitle   string                    `db:"problem_title"`
		UserID         uint64                    `db:"user_id"`
		ContextType    protocol.ContextType      `db:"context_type"`
		Status         protocol.SubmissionStatus `db:"status"`
		FinalVerdict   *protocol.Verdict         `db:"final_verdict"`
		RetryCount     uint8                     `db:"retry_count"`
		ActiveAttempt  *uint64                   `db:"active_attempt_id"`
		AttemptNo      uint32                    `db:"attempt_no"`
		AttemptStatus  *protocol.AttemptStatus   `db:"attempt_status"`
		Phase          *protocol.JudgePhase      `db:"phase"`
		WorkerID       *string                   `db:"worker_id"`
		LeaseUntil     *time.Time                `db:"lease_until"`
		InfraErrorCode *string                   `db:"infra_error_code"`
		AcceptedAt     time.Time                 `db:"accepted_at"`
		UpdatedAt      time.Time                 `db:"updated_at"`
	}
	if err := r.db.SelectContext(ctx, &rows, q, listArgs...); err != nil {
		return nil, 0, err
	}
	out := make([]judge.AdminTaskSummary, 0, len(rows))
	for _, r := range rows {
		var attStr *string
		if r.ActiveAttempt != nil {
			s := strconv.FormatUint(*r.ActiveAttempt, 10)
			attStr = &s
		}
		out = append(out, judge.AdminTaskSummary{
			SubmissionID:   strconv.FormatUint(r.ID, 10),
			ProblemTitle:   r.ProblemTitle,
			UserID:         strconv.FormatUint(r.UserID, 10),
			ContextType:    r.ContextType,
			Status:         r.Status,
			Phase:          r.Phase,
			AttemptNo:      r.AttemptNo,
			WorkerID:       r.WorkerID,
			LeaseUntil:     r.LeaseUntil,
			Verdict:        r.FinalVerdict,
			FinalVerdict:   r.FinalVerdict,
			RetryCount:     r.RetryCount,
			ActiveAttempt:  attStr,
			AttemptStatus:  r.AttemptStatus,
			InfraErrorCode: r.InfraErrorCode,
			AcceptedAt:     r.AcceptedAt.UTC(),
			UpdatedAt:      r.UpdatedAt.UTC(),
		})
	}
	return out, total, nil
}

func (r *Repository) RecoverFailedSubmission(ctx context.Context, tx *sqlx.Tx, submissionID uint64, dbNow time.Time) (uint64, uint32, bool, error) {
	// 锁序：先查上下文（考试锁）与守卫，再锁 submission（对应 §4.8.1）
	var guardMax int
	if err := tx.GetContext(ctx, &guardMax, `SELECT max_pending FROM system_guard WHERE id = 1 FOR UPDATE`); err != nil {
		return 0, 0, false, err
	}
	const q = `
		SELECT s.id, s.status, s.active_attempt_id, s.context_type, e.state AS exam_state
		FROM submission s
		LEFT JOIN exam_record er ON er.id = s.exam_record_id
		LEFT JOIN exam e ON e.id = er.exam_id
		WHERE s.id = ?
		FOR UPDATE`
	var row struct {
		ID              uint64                    `db:"id"`
		Status          protocol.SubmissionStatus `db:"status"`
		ActiveAttemptID *uint64                   `db:"active_attempt_id"`
		ContextType     protocol.ContextType      `db:"context_type"`
		ExamState       *protocol.ExamState       `db:"exam_state"`
	}
	if err := tx.GetContext(ctx, &row, q, submissionID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, 0, false, protocol.ErrNotFound
		}
		return 0, 0, false, err
	}
	// 已发布成绩（CLOSED）的考试拒绝人工恢复（§6.1）
	if row.ExamState != nil && *row.ExamState == protocol.ExamClosed {
		return 0, 0, false, fmt.Errorf("%w: cannot recover submission after exam closed", protocol.ErrConflict)
	}
	var maxNo uint32
	if err := tx.GetContext(ctx, &maxNo, `SELECT COALESCE(MAX(attempt_no), 0) FROM judge_attempt WHERE submission_id = ?`, submissionID); err != nil {
		return 0, 0, false, err
	}
	// 幂等语义：若已被恢复为非 FAILED 状态，返回当前 active_attempt_id，不再创建新尝试（§4.8.3）
	if row.Status != protocol.SubmissionFailed {
		if row.ActiveAttemptID != nil {
			return *row.ActiveAttemptID, maxNo, true, nil
		}
		return 0, maxNo, true, nil
	}
	nextNo := maxNo + 1
	res, err := tx.ExecContext(ctx, `
		INSERT INTO judge_attempt (submission_id, attempt_no, status, created_at, last_dispatch_at)
		VALUES (?, ?, 'CREATED', ?, ?)`, submissionID, nextNo, dbNow, dbNow)
	if err != nil {
		return 0, 0, false, err
	}
	attID, err := res.LastInsertId()
	if err != nil {
		return 0, 0, false, err
	}
	newID := uint64(attID)
	if _, err := tx.ExecContext(ctx, `
		UPDATE submission SET status = 'QUEUED', final_verdict = NULL, retry_count = 0, retry_at = NULL, finished_at = NULL, active_attempt_id = ?, updated_at = ?
		WHERE id = ?`, newID, dbNow, submissionID); err != nil {
		return 0, 0, false, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO outbox_event (judge_attempt_id, event_type, schema_version, status, publish_attempts, next_publish_at, created_at)
		VALUES (?, 'JUDGE_REQUESTED', 1, 'PENDING', 0, ?, ?)`, newID, dbNow, dbNow); err != nil {
		return 0, 0, false, err
	}
	return newID, nextNo, false, nil
}
