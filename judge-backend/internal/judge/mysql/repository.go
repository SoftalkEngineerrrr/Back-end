package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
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
	// ISSUE-005: 严格按单表锁序先锁 submission 再锁 judge_attempt，不锁只读 problem_version，彻底消除 AB-BA 死锁与热门题串行化
	var subID uint64
	if err := tx.GetContext(ctx, &subID, `SELECT submission_id FROM judge_attempt WHERE id = ?`, attemptID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, protocol.ErrNotFound
		}
		return nil, err
	}
	var srow struct {
		SubmissionID       uint64            `db:"id"`
		ProblemVersionID   uint64            `db:"problem_version_id"`
		Language           protocol.Language `db:"language"`
		SourceCode         string            `db:"source_code"`
		VersionContentHash string            `db:"version_content_hash"`
		EnvironmentDigest  string            `db:"environment_digest"`
		ActiveAttemptID    *uint64           `db:"active_attempt_id"`
	}
	if err := tx.GetContext(ctx, &srow, `
		SELECT id, problem_version_id, language, source_code, version_content_hash, environment_digest, active_attempt_id
		FROM submission WHERE id = ? FOR UPDATE`, subID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, protocol.ErrNotFound
		}
		return nil, err
	}
	var attemptStatus protocol.AttemptStatus
	if err := tx.GetContext(ctx, &attemptStatus, `SELECT status FROM judge_attempt WHERE id = ? FOR UPDATE`, attemptID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, protocol.ErrNotFound
		}
		return nil, err
	}
	if srow.ActiveAttemptID == nil || *srow.ActiveAttemptID != attemptID || attemptStatus != protocol.AttemptCreated {
		return nil, protocol.ErrInvalidTransition
	}

	var pvrow struct {
		CheckerType      protocol.CheckerType `db:"checker_type"`
		TimeLimitMS      uint32               `db:"time_limit_ms"`
		WallLimitMS      uint32               `db:"wall_limit_ms"`
		MemoryLimitKB    uint32               `db:"memory_limit_kb"`
		OutputLimitBytes uint32               `db:"output_limit_bytes"`
	}
	if err := tx.GetContext(ctx, &pvrow, `
		SELECT checker_type, time_limit_ms, wall_limit_ms, memory_limit_kb, output_limit_bytes
		FROM problem_version WHERE id = ?`, srow.ProblemVersionID); err != nil {
		return nil, err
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
		dbNow, srow.SubmissionID, attemptID); err != nil {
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
	if err := tx.SelectContext(ctx, &tcs, tcQ, srow.ProblemVersionID); err != nil {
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
		SubmissionID:       srow.SubmissionID,
		ProblemVersionID:   srow.ProblemVersionID,
		Language:           srow.Language,
		SourceCode:         srow.SourceCode,
		VersionContentHash: srow.VersionContentHash,
		EnvironmentDigest:  srow.EnvironmentDigest,
		CheckerType:        pvrow.CheckerType,
		Limits: protocol.ExecutionLimits{
			TimeLimitMS:      pvrow.TimeLimitMS,
			WallLimitMS:      pvrow.WallLimitMS,
			MemoryLimitKB:    pvrow.MemoryLimitKB,
			OutputLimitBytes: pvrow.OutputLimitBytes,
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
			// ISSUE-010: 无效归属或失效租约统一返回 404，对齐 OpenAPI 契约
			return nil, protocol.ErrNotFound
		}
		return nil, err
	}
	return &judge.ArtifactAccessMeta{ObjectKey: key}, nil
}

func (r *Repository) LockForReport(ctx context.Context, tx *sqlx.Tx, attemptID uint64) (*judge.AttemptStatusSnapshot, error) {
	// ISSUE-005: 严格按单表锁序先锁 submission 再锁 judge_attempt
	var subID uint64
	if err := tx.GetContext(ctx, &subID, `SELECT submission_id FROM judge_attempt WHERE id = ?`, attemptID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, protocol.ErrNotFound
		}
		return nil, err
	}
	var srow struct {
		SubmissionID       uint64                    `db:"id"`
		ContextType        protocol.ContextType      `db:"context_type"`
		ProblemVersionID   uint64                    `db:"problem_version_id"`
		VersionContentHash string                    `db:"version_content_hash"`
		SubmissionStatus   protocol.SubmissionStatus `db:"status"`
		ActiveAttemptID    *uint64                   `db:"active_attempt_id"`
	}
	if err := tx.GetContext(ctx, &srow, `
		SELECT id, context_type, problem_version_id, version_content_hash, status, active_attempt_id
		FROM submission WHERE id = ? FOR UPDATE`, subID); err != nil {
		return nil, err
	}
	var arow struct {
		AttemptStatus  protocol.AttemptStatus `db:"status"`
		LeaseTokenHash *string                `db:"lease_token_hash"`
		LeaseUntil     *time.Time             `db:"lease_until"`
		ReportHash     *string                `db:"report_hash"`
	}
	if err := tx.GetContext(ctx, &arow, `
		SELECT status, lease_token_hash, lease_until, report_hash
		FROM judge_attempt WHERE id = ? AND submission_id = ? FOR UPDATE`, attemptID, subID); err != nil {
		return nil, err
	}
	isActive := srow.ActiveAttemptID != nil && *srow.ActiveAttemptID == attemptID
	return &judge.AttemptStatusSnapshot{
		AttemptID:          attemptID,
		SubmissionID:       srow.SubmissionID,
		ContextType:        srow.ContextType,
		ProblemVersionID:   srow.ProblemVersionID,
		VersionContentHash: srow.VersionContentHash,
		IsActiveAttempt:    isActive,
		AttemptStatus:      arow.AttemptStatus,
		SubmissionStatus:   srow.SubmissionStatus,
		LeaseTokenHash:     arow.LeaseTokenHash,
		LeaseUntil:         arow.LeaseUntil,
		ReportHash:         arow.ReportHash,
	}, nil
}

func (r *Repository) SaveCaseResultsAndFinish(ctx context.Context, tx *sqlx.Tx, snap *judge.AttemptStatusSnapshot, req protocol.ResultReportRequest, dbNow time.Time) error {
	// ISSUE-010: 服务端独立校验 testCaseId 归属本题版本、verdict 枚举合法、AC 覆盖全测试点、隐藏测试点预览强制置空
	var tcRows []struct {
		ID       uint64 `db:"id"`
		IsSample bool   `db:"is_sample"`
	}
	if err := tx.SelectContext(ctx, &tcRows, `SELECT id, is_sample FROM test_case WHERE problem_version_id = ?`, snap.ProblemVersionID); err != nil {
		return err
	}
	validCases := make(map[uint64]bool, len(tcRows))
	for _, tc := range tcRows {
		validCases[tc.ID] = tc.IsSample
	}
	seenCases := make(map[uint64]struct{}, len(req.CaseResults))
	allAC := true
	for _, cr := range req.CaseResults {
		if !protocol.IsValidCaseVerdict(cr.Verdict) {
			return fmt.Errorf("%w: invalid case verdict %q", protocol.ErrValidation, cr.Verdict)
		}
		tcID, err := strconv.ParseUint(cr.TestCaseID, 10, 64)
		if err != nil {
			return protocol.ErrValidation
		}
		isSample, exists := validCases[tcID]
		if !exists {
			return fmt.Errorf("%w: testCaseId %d does not belong to problem version", protocol.ErrValidation, tcID)
		}
		if _, dup := seenCases[tcID]; dup {
			return fmt.Errorf("%w: duplicate testCaseId %d in report", protocol.ErrValidation, tcID)
		}
		seenCases[tcID] = struct{}{}
		if cr.Verdict != protocol.VerdictAC {
			allAC = false
		}
		var preview *string
		if isSample && cr.SampleOutputPreview != nil {
			trimmed := protocol.TruncateUTF8Bytes(*cr.SampleOutputPreview, 4096)
			preview = &trimmed
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO case_result
				(judge_attempt_id, test_case_id, verdict, cpu_ms, wall_ms, memory_kb, exit_code, term_signal, output_hash, sample_output_preview)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			snap.AttemptID, tcID, cr.Verdict, cr.CPUMS, cr.WallMS, cr.MemoryKB, cr.ExitCode, cr.TermSignal, cr.OutputHash, preview); err != nil {
			return err
		}
	}
	if req.Verdict == protocol.VerdictAC {
		if len(validCases) == 0 || len(seenCases) != len(validCases) || !allAC {
			return fmt.Errorf("%w: AC verdict requires all %d test cases to pass", protocol.ErrValidation, len(validCases))
		}
	}
	var compileLog *string
	if req.CompileLog != nil {
		trimmed := protocol.TruncateUTF8Bytes(*req.CompileLog, protocol.MaxCompileLogBytes)
		compileLog = &trimmed
	}
	attRes, err := tx.ExecContext(ctx, `
		UPDATE judge_attempt
		SET status = 'SUCCEEDED', phase = 'REPORTING', verdict = ?, report_hash = ?, compile_log = ?, finished_at = ?
		WHERE id = ? AND status = 'LEASED'`,
		req.Verdict, req.ReportHash, compileLog, dbNow, snap.AttemptID)
	if err != nil {
		return err
	}
	if n, err := attRes.RowsAffected(); err != nil || n == 0 {
		return protocol.ErrStaleLease
	}
	subRes, err := tx.ExecContext(ctx, `
		UPDATE submission
		SET status = 'FINISHED', final_verdict = ?, finished_at = ?, updated_at = ?
		WHERE id = ? AND active_attempt_id = ?`,
		req.Verdict, dbNow, dbNow, snap.SubmissionID, snap.AttemptID)
	if err != nil {
		return err
	}
	if n, err := subRes.RowsAffected(); err != nil || n == 0 {
		return protocol.ErrStaleLease
	}
	return nil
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
	// ISSUE-005 & ISSUE-016: 按 submission -> judge_attempt 锁序确认活跃态，且已有 PENDING/PUBLISHING 事件时跳过新增防无限膨胀
	var subID uint64
	if err := tx.GetContext(ctx, &subID, `SELECT submission_id FROM judge_attempt WHERE id = ?`, attemptID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	var activeID *uint64
	if err := tx.GetContext(ctx, &activeID, `SELECT active_attempt_id FROM submission WHERE id = ? FOR UPDATE`, subID); err != nil {
		return err
	}
	var status protocol.AttemptStatus
	if err := tx.GetContext(ctx, &status, `SELECT status FROM judge_attempt WHERE id = ? FOR UPDATE`, attemptID); err != nil {
		return err
	}
	if activeID == nil || *activeID != attemptID || status != protocol.AttemptCreated {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE judge_attempt SET last_dispatch_at = ? WHERE id = ?`, dbNow, attemptID); err != nil {
		return err
	}
	var inflight int
	if err := tx.GetContext(ctx, &inflight, `
		SELECT COUNT(*) FROM outbox_event
		WHERE judge_attempt_id = ? AND status IN ('PENDING', 'PUBLISHING')`, attemptID); err != nil {
		return err
	}
	if inflight > 0 {
		return nil // 已有未投递完成的 Outbox 事件，不重复插入（ISSUE-016）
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

func (r *Repository) RecoverFailedSubmission(ctx context.Context, tx *sqlx.Tx, submissionID uint64, idempotencyKey, reason string, dbNow time.Time) (uint64, uint32, protocol.SubmissionStatus, bool, error) {
	// ISSUE-005: 严格按全局单表锁序 system_guard -> exam -> submission 锁定，消除与 PublishGrades 的 AB-BA 死锁
	var meta struct {
		ExamID *uint64 `db:"exam_id"`
	}
	if err := tx.GetContext(ctx, &meta, `
		SELECT er.exam_id
		FROM submission s
		LEFT JOIN exam_record er ON er.id = s.exam_record_id
		WHERE s.id = ?`, submissionID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, 0, "", false, protocol.ErrNotFound
		}
		return 0, 0, "", false, err
	}

	var guardMax int
	if err := tx.GetContext(ctx, &guardMax, `SELECT max_pending FROM system_guard WHERE id = 1 FOR UPDATE`); err != nil {
		return 0, 0, "", false, err
	}
	var examState *protocol.ExamState
	if meta.ExamID != nil {
		var st protocol.ExamState
		if err := tx.GetContext(ctx, &st, `SELECT state FROM exam WHERE id = ? FOR UPDATE`, *meta.ExamID); err != nil {
			return 0, 0, "", false, err
		}
		examState = &st
	}

	var row struct {
		ID              uint64                    `db:"id"`
		Status          protocol.SubmissionStatus `db:"status"`
		ActiveAttemptID *uint64                   `db:"active_attempt_id"`
		ContextType     protocol.ContextType      `db:"context_type"`
	}
	if err := tx.GetContext(ctx, &row, `
		SELECT id, status, active_attempt_id, context_type
		FROM submission WHERE id = ? FOR UPDATE`, submissionID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, 0, "", false, protocol.ErrNotFound
		}
		return 0, 0, "", false, err
	}

	// ISSUE-008: 校验 Idempotency-Key 幂等性与冲突（同键同 submission 同 reason 返回原恢复结果，异目标/异 reason 返回 409 IDEMPOTENCY_CONFLICT）
	var prevAudit struct {
		TargetID   uint64 `db:"target_id"`
		DetailJSON string `db:"detail_json"`
	}
	auditErr := tx.GetContext(ctx, &prevAudit, `
		SELECT target_id, CAST(detail_json AS CHAR) AS detail_json
		FROM audit_log
		WHERE action = 'SUBMISSION_RECOVERED' AND target_type = 'submission'
			AND JSON_UNQUOTE(JSON_EXTRACT(detail_json, '$.idempotencyKey')) = ?
		ORDER BY id DESC
		LIMIT 1`, idempotencyKey)
	if auditErr == nil {
		var detail struct {
			Reason       string `json:"reason"`
			NewAttemptID uint64 `json:"newAttemptId"`
			AttemptNo    uint32 `json:"attemptNo"`
		}
		_ = json.Unmarshal([]byte(prevAudit.DetailJSON), &detail)
		if prevAudit.TargetID != submissionID || detail.Reason != reason {
			return 0, 0, "", false, protocol.ErrIdempotencyConflict
		}
		return detail.NewAttemptID, detail.AttemptNo, row.Status, true, nil
	} else if !errors.Is(auditErr, sql.ErrNoRows) {
		return 0, 0, "", false, auditErr
	}

	// 已发布成绩（CLOSED）的考试拒绝人工恢复（§6.1）
	if examState != nil && *examState == protocol.ExamClosed {
		return 0, 0, "", false, fmt.Errorf("%w: cannot recover submission after exam closed", protocol.ErrConflict)
	}
	// ISSUE-008: VALIDATION 上下文失败后版本已退回 DRAFT，禁止人工恢复（须由教师重新校验，§5.3.4）
	if row.ContextType == protocol.ContextValidation {
		return 0, 0, "", false, fmt.Errorf("%w: validation submission cannot be manually recovered", protocol.ErrConflict)
	}
	// ISSUE-008: 严禁对非 FAILED 状态（如 FINISHED/QUEUED/RUNNING/RETRY_WAIT）伪造 200 QUEUED，统一返 409 CONFLICT
	if row.Status != protocol.SubmissionFailed {
		return 0, 0, "", false, fmt.Errorf("%w: only FAILED submission can be recovered (current=%s)", protocol.ErrConflict, row.Status)
	}
	// ISSUE-008: 受 system_guard.max_pending 全局容量保护（§5.3.16）
	var globalPending int
	if err := tx.GetContext(ctx, &globalPending, `SELECT COUNT(*) FROM submission WHERE status IN ('QUEUED', 'RUNNING', 'RETRY_WAIT')`); err != nil {
		return 0, 0, "", false, err
	}
	if guardMax > 0 && globalPending >= guardMax {
		return 0, 0, "", false, protocol.ErrCapacityExceeded
	}

	var maxNo uint32
	if err := tx.GetContext(ctx, &maxNo, `SELECT COALESCE(MAX(attempt_no), 0) FROM judge_attempt WHERE submission_id = ?`, submissionID); err != nil {
		return 0, 0, "", false, err
	}
	nextNo := maxNo + 1
	res, err := tx.ExecContext(ctx, `
		INSERT INTO judge_attempt (submission_id, attempt_no, status, created_at, last_dispatch_at)
		VALUES (?, ?, 'CREATED', ?, ?)`, submissionID, nextNo, dbNow, dbNow)
	if err != nil {
		return 0, 0, "", false, err
	}
	attID, err := res.LastInsertId()
	if err != nil {
		return 0, 0, "", false, err
	}
	newID := uint64(attID)
	if _, err := tx.ExecContext(ctx, `
		UPDATE submission SET status = 'QUEUED', final_verdict = NULL, retry_count = 0, retry_at = NULL, finished_at = NULL, active_attempt_id = ?, updated_at = ?
		WHERE id = ?`, newID, dbNow, submissionID); err != nil {
		return 0, 0, "", false, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO outbox_event (judge_attempt_id, event_type, schema_version, status, publish_attempts, next_publish_at, created_at)
		VALUES (?, 'JUDGE_REQUESTED', 1, 'PENDING', 0, ?, ?)`, newID, dbNow, dbNow); err != nil {
		return 0, 0, "", false, err
	}
	return newID, nextNo, protocol.SubmissionQueued, false, nil
}
