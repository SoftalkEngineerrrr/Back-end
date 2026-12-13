package mysql

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
	"github.com/SoftalkEngineerrrr/Back-end/internal/submission"
)

// Repository 实现 submission.SubmissionRepository、SubmissionContextResolver 与 OutboxRepository（对应 §5.3.11、§5.3.14、§5.3.16）。
type Repository struct {
	db               *sqlx.DB
	trustedEnvDigest string
}

// NewRepository 创建 submission MySQL 仓储。
func NewRepository(db *sqlx.DB, trustedEnvDigest string) *Repository {
	return &Repository{db: db, trustedEnvDigest: trustedEnvDigest}
}

func (r *Repository) FindByUserAndKey(ctx context.Context, ext sqlx.QueryerContext, userID uint64, idempotencyKey string) (*submission.Submission, error) {
	const q = `
		SELECT id, user_id, context_type, problem_version_id, exam_record_id, paper_item_id,
			language, source_code, source_hash, idempotency_key, request_hash, environment_digest,
			version_content_hash, status, active_attempt_id, final_verdict, retry_count, retry_at,
			accepted_at, finished_at, updated_at
		FROM submission
		WHERE user_id = ? AND idempotency_key = ?
		LIMIT 1`
	var s submission.Submission
	if err := sqlx.GetContext(ctx, ext, &s, q, userID, idempotencyKey); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, protocol.ErrNotFound
		}
		return nil, err
	}
	return &s, nil
}

// LockUserAndGuardForSubmit 严格按全局统一锁序先锁 system_guard(1) 再锁 app_user，消除与 RecoverFailedSubmission/ValidateVersion 的死锁（ISSUE-005）。
func (r *Repository) LockUserAndGuardForSubmit(ctx context.Context, tx *sqlx.Tx, userID uint64) (*time.Time, int, int, int, error) {
	var maxPending int
	if err := tx.GetContext(ctx, &maxPending, `SELECT max_pending FROM system_guard WHERE id = 1 FOR UPDATE`); err != nil {
		return nil, 0, 0, 0, err
	}
	var lastSubmitAt *time.Time
	if err := tx.GetContext(ctx, &lastSubmitAt, `SELECT last_submit_at FROM app_user WHERE id = ? FOR UPDATE`, userID); err != nil {
		return nil, 0, 0, 0, err
	}
	var userPending int
	if err := tx.GetContext(ctx, &userPending, `SELECT COUNT(*) FROM submission WHERE user_id = ? AND status IN ('QUEUED', 'RUNNING', 'RETRY_WAIT')`, userID); err != nil {
		return nil, 0, 0, 0, err
	}
	var globalPending int
	if err := tx.GetContext(ctx, &globalPending, `SELECT COUNT(*) FROM submission WHERE status IN ('QUEUED', 'RUNNING', 'RETRY_WAIT')`); err != nil {
		return nil, 0, 0, 0, err
	}
	return lastSubmitAt, userPending, maxPending, globalPending, nil
}

// ResolveForSubmit 在同一事务中锁定并解析目标版本、考试成员资格与时间窗口（对应 BR-01、BR-03、§4.8.1）。
func (r *Repository) ResolveForSubmit(ctx context.Context, tx *sqlx.Tx, userID uint64, cmd submission.SubmitCommand, dbNow time.Time) (*submission.ResolvedContext, error) {
	if cmd.ExamID == nil {
		return r.resolvePracticeForSubmit(ctx, tx, userID, cmd)
	}
	return r.resolveExamForSubmit(ctx, tx, userID, cmd, dbNow)
}

func (r *Repository) resolvePracticeForSubmit(ctx context.Context, tx *sqlx.Tx, userID uint64, cmd submission.SubmitCommand) (*submission.ResolvedContext, error) {
	// ISSUE-005: 拆分 JOIN FOR UPDATE，仅按单表锁序锁定 problem 行，不锁只读 READY 的 problem_version
	const pq = `SELECT visibility, status AS p_status, owner_id, current_version_id FROM problem WHERE id = ? FOR UPDATE`
	var prow struct {
		Visibility       protocol.ProblemVisibility `db:"visibility"`
		PStatus          protocol.ProblemStatus     `db:"p_status"`
		OwnerID          uint64                     `db:"owner_id"`
		CurrentVersionID *uint64                    `db:"current_version_id"`
	}
	if err := tx.GetContext(ctx, &prow, pq, cmd.ProblemID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return &submission.ResolvedContext{HasProblemAccess: false}, nil
		}
		return nil, err
	}
	if prow.CurrentVersionID == nil || prow.PStatus != protocol.ProblemActive || (prow.Visibility != protocol.VisibilityPublic && prow.OwnerID != userID) {
		return &submission.ResolvedContext{HasProblemAccess: false}, nil
	}
	var vrow struct {
		ID          uint64                 `db:"id"`
		Status      protocol.VersionStatus `db:"status"`
		ContentHash *string                `db:"content_hash"`
	}
	if err := tx.GetContext(ctx, &vrow, `SELECT id, status, content_hash FROM problem_version WHERE id = ?`, *prow.CurrentVersionID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return &submission.ResolvedContext{HasProblemAccess: false}, nil
		}
		return nil, err
	}
	if vrow.Status != protocol.VersionReady || vrow.ContentHash == nil {
		return &submission.ResolvedContext{HasProblemAccess: false}, nil
	}
	return &submission.ResolvedContext{
		ContextType:        protocol.ContextPractice,
		ProblemVersionID:   vrow.ID,
		VersionContentHash: *vrow.ContentHash,
		EnvironmentDigest:  r.trustedEnvDigest,
		AllowedLanguages:   protocol.AllLanguages(),
		HasProblemAccess:   true,
	}, nil
}

func (r *Repository) resolveExamForSubmit(ctx context.Context, tx *sqlx.Tx, userID uint64, cmd submission.SubmitCommand, dbNow time.Time) (*submission.ResolvedContext, error) {
	const examQ = `SELECT id, paper_id, state, start_at, end_at, environment_digest, CAST(allowed_languages AS CHAR) AS allowed_languages FROM exam WHERE id = ? FOR UPDATE`
	var ex struct {
		ID                uint64             `db:"id"`
		PaperID           uint64             `db:"paper_id"`
		State             protocol.ExamState `db:"state"`
		StartAt           time.Time          `db:"start_at"`
		EndAt             time.Time          `db:"end_at"`
		EnvironmentDigest string             `db:"environment_digest"`
		AllowedLanguages  string             `db:"allowed_languages"`
	}
	if err := tx.GetContext(ctx, &ex, examQ, *cmd.ExamID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return &submission.ResolvedContext{HasProblemAccess: false}, nil
		}
		return nil, err
	}
	if ex.State == protocol.ExamDraft {
		return &submission.ResolvedContext{HasProblemAccess: false}, nil
	}
	var memberCnt int
	if err := tx.GetContext(ctx, &memberCnt, `SELECT COUNT(*) FROM exam_member WHERE exam_id = ? AND user_id = ?`, ex.ID, userID); err != nil {
		return nil, err
	}
	// ISSUE-007: 先判成员资格再查考卷题目，消除非成员利用 403/404 枚举考题的预言机
	if memberCnt == 0 {
		return &submission.ResolvedContext{
			ContextType:      protocol.ContextExam,
			ExamID:           &ex.ID,
			HasProblemAccess: true,
			IsExamMember:     false,
		}, nil
	}
	const itemQ = `
		SELECT pi.id AS paper_item_id, pv.id AS version_id, pv.content_hash
		FROM paper_item pi
		JOIN problem_version pv ON pv.id = pi.problem_version_id
		WHERE pi.paper_id = ? AND pv.problem_id = ? AND pv.status = 'READY'
		LIMIT 1`
	var item struct {
		PaperItemID uint64  `db:"paper_item_id"`
		VersionID   uint64  `db:"version_id"`
		ContentHash *string `db:"content_hash"`
	}
	if err := tx.GetContext(ctx, &item, itemQ, ex.PaperID, cmd.ProblemID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return &submission.ResolvedContext{HasProblemAccess: false}, nil
		}
		return nil, err
	}
	if item.ContentHash == nil {
		return &submission.ResolvedContext{HasProblemAccess: false}, nil
	}
	allowed := protocol.ParseAllowedLanguages(ex.AllowedLanguages)
	windowOpen := protocol.IsExamSubmissionWindowOpen(ex.State, ex.StartAt, ex.EndAt, dbNow)

	return &submission.ResolvedContext{
		ContextType:        protocol.ContextExam,
		ProblemVersionID:   item.VersionID,
		VersionContentHash: *item.ContentHash,
		EnvironmentDigest:  ex.EnvironmentDigest,
		ExamID:             &ex.ID,
		PaperItemID:        &item.PaperItemID,
		AllowedLanguages:   allowed,
		HasProblemAccess:   true,
		IsExamMember:       true,
		ExamWindowOpen:     windowOpen,
	}, nil
}

func (r *Repository) EnsureExamRecord(ctx context.Context, tx *sqlx.Tx, examID, userID uint64, dbNow time.Time) (uint64, error) {
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO exam_record (exam_id, user_id, joined_at)
		VALUES (?, ?, ?)
		ON DUPLICATE KEY UPDATE joined_at = COALESCE(joined_at, VALUES(joined_at))`,
		examID, userID, dbNow); err != nil {
		return 0, err
	}
	var id uint64
	err := tx.GetContext(ctx, &id, `SELECT id FROM exam_record WHERE exam_id = ? AND user_id = ? LIMIT 1`, examID, userID)
	return id, err
}

// SaveWithAttemptAndOutbox 在同一事务内写入 submission、首个 judge_attempt、outbox_event 并回填 active_attempt_id（对应 S01、D02、§5.3.11）。
func (r *Repository) SaveWithAttemptAndOutbox(ctx context.Context, tx *sqlx.Tx, sub *submission.Submission, dbNow time.Time) (uint64, error) {
	res, err := tx.ExecContext(ctx, `
		INSERT INTO submission
			(user_id, context_type, problem_version_id, exam_record_id, paper_item_id, language, source_code, source_hash,
			 idempotency_key, request_hash, environment_digest, version_content_hash, status, retry_count, accepted_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'QUEUED', 0, ?, ?)`,
		sub.UserID, sub.ContextType, sub.ProblemVersionID, sub.ExamRecordID, sub.PaperItemID,
		sub.Language, sub.SourceCode, sub.SourceHash, sub.IdempotencyKey, sub.RequestHash,
		sub.EnvironmentDigest, sub.VersionContentHash, dbNow, dbNow)
	if err != nil {
		return 0, err
	}
	subID, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	sub.ID = uint64(subID)

	attRes, err := tx.ExecContext(ctx, `
		INSERT INTO judge_attempt (submission_id, attempt_no, status, created_at, last_dispatch_at)
		VALUES (?, 1, 'CREATED', ?, ?)`, sub.ID, dbNow, dbNow)
	if err != nil {
		return 0, err
	}
	attID, err := attRes.LastInsertId()
	if err != nil {
		return 0, err
	}
	attemptID := uint64(attID)
	sub.ActiveAttemptID = &attemptID

	if _, err := tx.ExecContext(ctx, `UPDATE submission SET active_attempt_id = ? WHERE id = ?`, attemptID, sub.ID); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO outbox_event (judge_attempt_id, event_type, schema_version, status, publish_attempts, next_publish_at, created_at)
		VALUES (?, 'JUDGE_REQUESTED', 1, 'PENDING', 0, ?, ?)`, attemptID, dbNow, dbNow); err != nil {
		return 0, err
	}
	if sub.ContextType != protocol.ContextValidation {
		if _, err := tx.ExecContext(ctx, `UPDATE app_user SET last_submit_at = ? WHERE id = ?`, dbNow, sub.UserID); err != nil {
			return 0, err
		}
	}
	return attemptID, nil
}

// FindViewDetail 查询单次提交的完整详情、执行尝试历史与活跃尝试的逐点结果。
func (r *Repository) FindViewDetail(ctx context.Context, submissionID uint64) (*submission.SubmissionViewRecord, error) {
	const q = `
		SELECT
			s.*,
			pv.problem_id AS problem_id,
			p.title AS problem_title,
			pv.version_no AS version_no,
			pv.time_limit_ms AS time_limit_ms,
			pv.wall_limit_ms AS wall_limit_ms,
			pv.memory_limit_kb AS memory_limit_kb,
			pv.output_limit_bytes AS output_limit_bytes,
			(SELECT COUNT(*) FROM test_case tc WHERE tc.problem_version_id = pv.id) AS total_case_count,
			e.id AS exam_id,
			e.title AS exam_title,
			e.owner_id AS exam_owner_id,
			ja.phase AS active_phase,
			ja.compile_log AS compile_log
		FROM submission s
		JOIN problem_version pv ON pv.id = s.problem_version_id
		JOIN problem p ON p.id = pv.problem_id
		LEFT JOIN exam_record er ON er.id = s.exam_record_id
		LEFT JOIN exam e ON e.id = er.exam_id
		LEFT JOIN judge_attempt ja ON ja.id = s.active_attempt_id
		WHERE s.id = ?
		LIMIT 1`
	var row struct {
		submission.Submission
		ProblemID        uint64               `db:"problem_id"`
		ProblemTitle     string               `db:"problem_title"`
		VersionNo        uint32               `db:"version_no"`
		TimeLimitMS      uint32               `db:"time_limit_ms"`
		WallLimitMS      uint32               `db:"wall_limit_ms"`
		MemoryLimitKB    uint32               `db:"memory_limit_kb"`
		OutputLimitBytes uint32               `db:"output_limit_bytes"`
		TotalCaseCount   int                  `db:"total_case_count"`
		ExamID           *uint64              `db:"exam_id"`
		ExamTitle        *string              `db:"exam_title"`
		ExamOwnerID      *uint64              `db:"exam_owner_id"`
		ActivePhase      *protocol.JudgePhase `db:"active_phase"`
		CompileLog       *string              `db:"compile_log"`
	}
	if err := r.db.GetContext(ctx, &row, q, submissionID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, protocol.ErrNotFound
		}
		return nil, err
	}
	out := &submission.SubmissionViewRecord{
		Submission:     row.Submission,
		ProblemID:      row.ProblemID,
		ProblemTitle:   row.ProblemTitle,
		VersionNo:      row.VersionNo,
		TotalCaseCount: row.TotalCaseCount,
		Limits: protocol.ExecutionLimits{
			TimeLimitMS:      row.TimeLimitMS,
			WallLimitMS:      row.WallLimitMS,
			MemoryLimitKB:    row.MemoryLimitKB,
			OutputLimitBytes: row.OutputLimitBytes,
		},
		ExamID:      row.ExamID,
		ExamTitle:   row.ExamTitle,
		ExamOwnerID: row.ExamOwnerID,
		ActivePhase: row.ActivePhase,
		CompileLog:  row.CompileLog,
	}

	attempts, err := r.loadAttemptViews(ctx, submissionID)
	if err != nil {
		return nil, err
	}
	out.Attempts = attempts

	if row.ActiveAttemptID != nil {
		cases, err := r.loadCaseResultViews(ctx, *row.ActiveAttemptID)
		if err != nil {
			return nil, err
		}
		out.Cases = cases
	}
	return out, nil
}

func (r *Repository) loadAttemptViews(ctx context.Context, submissionID uint64) ([]submission.AttemptView, error) {
	const attQ = `
		SELECT attempt_no, status, phase, worker_id, lease_until, verdict, infra_error_code, started_at, finished_at
		FROM judge_attempt
		WHERE submission_id = ?
		ORDER BY attempt_no ASC`
	var attRows []struct {
		AttemptNo      uint32                 `db:"attempt_no"`
		Status         protocol.AttemptStatus `db:"status"`
		Phase          *protocol.JudgePhase   `db:"phase"`
		WorkerID       *string                `db:"worker_id"`
		LeaseUntil     *time.Time             `db:"lease_until"`
		Verdict        *protocol.Verdict      `db:"verdict"`
		InfraErrorCode *string                `db:"infra_error_code"`
		StartedAt      *time.Time             `db:"started_at"`
		FinishedAt     *time.Time             `db:"finished_at"`
	}
	if err := r.db.SelectContext(ctx, &attRows, attQ, submissionID); err != nil {
		return nil, err
	}
	out := make([]submission.AttemptView, 0, len(attRows))
	for _, a := range attRows {
		out = append(out, submission.AttemptView{
			AttemptNo:      a.AttemptNo,
			Status:         a.Status,
			Phase:          a.Phase,
			WorkerID:       a.WorkerID,
			LeaseUntil:     a.LeaseUntil,
			Verdict:        a.Verdict,
			InfraErrorCode: a.InfraErrorCode,
			StartedAt:      a.StartedAt,
			FinishedAt:     a.FinishedAt,
		})
	}
	return out, nil
}

func (r *Repository) loadCaseResultViews(ctx context.Context, activeAttemptID uint64) ([]submission.CaseResultView, error) {
	const caseQ = `
		SELECT tc.ordinal, tc.is_sample, tc.expected_key, cr.verdict, cr.cpu_ms, cr.wall_ms, cr.memory_kb, cr.sample_output_preview
		FROM case_result cr
		JOIN test_case tc ON tc.id = cr.test_case_id
		WHERE cr.judge_attempt_id = ?
		ORDER BY tc.ordinal ASC`
	var cases []struct {
		Ordinal             uint16           `db:"ordinal"`
		IsSample            bool             `db:"is_sample"`
		ExpectedKey         string           `db:"expected_key"`
		Verdict             protocol.Verdict `db:"verdict"`
		CPUMS               uint32           `db:"cpu_ms"`
		WallMS              uint32           `db:"wall_ms"`
		MemoryKB            uint32           `db:"memory_kb"`
		SampleOutputPreview *string          `db:"sample_output_preview"`
	}
	if err := r.db.SelectContext(ctx, &cases, caseQ, activeAttemptID); err != nil {
		return nil, err
	}
	out := make([]submission.CaseResultView, 0, len(cases))
	for _, c := range cases {
		out = append(out, submission.CaseResultView{
			Ordinal:      c.Ordinal,
			IsSample:     c.IsSample,
			Verdict:      c.Verdict,
			CPUMS:        c.CPUMS,
			WallMS:       c.WallMS,
			MemoryKB:     c.MemoryKB,
			ActualOutput: c.SampleOutputPreview,
			ExpectedKey:  c.ExpectedKey,
		})
	}
	return out, nil
}

func (r *Repository) ListViews(ctx context.Context, filter submission.ListFilter) ([]submission.SubmissionListItemDTO, int64, error) {
	where := "WHERE 1=1"
	args := make([]any, 0, 8)

	// 对象级可见边界（BR-11）：默认仅本人；教师显式按自己考试过滤可查本场考试提交；不开放全站他人代码列表
	if filter.ExamID != nil && (filter.ViewerRole == protocol.RoleTeacher || filter.ViewerRole == protocol.RoleAdmin) {
		where += " AND e.id = ?"
		args = append(args, *filter.ExamID)
		if filter.ViewerRole == protocol.RoleTeacher {
			where += " AND e.owner_id = ?"
			args = append(args, filter.ViewerUserID)
		}
	} else {
		where += " AND s.user_id = ?"
		args = append(args, filter.ViewerUserID)
		if filter.ExamID != nil {
			where += " AND e.id = ?"
			args = append(args, *filter.ExamID)
		}
	}

	if filter.ContextType != nil && *filter.ContextType != "" {
		where += " AND s.context_type = ?"
		args = append(args, *filter.ContextType)
	}
	if filter.Status != nil && *filter.Status != "" {
		where += " AND s.status = ?"
		args = append(args, *filter.Status)
	}
	if filter.Verdict != nil && *filter.Verdict != "" {
		where += " AND s.final_verdict = ?"
		args = append(args, *filter.Verdict)
	}
	if filter.ProblemID != nil {
		where += " AND pv.problem_id = ?"
		args = append(args, *filter.ProblemID)
	}

	fromJoin := `
		FROM submission s
		JOIN problem_version pv ON pv.id = s.problem_version_id
		JOIN problem p ON p.id = pv.problem_id
		LEFT JOIN exam_record er ON er.id = s.exam_record_id
		LEFT JOIN exam e ON e.id = er.exam_id `

	var total int64
	if err := r.db.GetContext(ctx, &total, `SELECT COUNT(*) `+fromJoin+where, args...); err != nil {
		return nil, 0, err
	}
	offset := (filter.Page - 1) * filter.Size
	listQ := `
		SELECT s.id, pv.problem_id, p.title AS problem_title, e.title AS exam_title,
			s.context_type, s.status, s.final_verdict, s.accepted_at, s.language ` +
		fromJoin + where + ` ORDER BY s.id DESC LIMIT ? OFFSET ?`
	listArgs := append(append([]any{}, args...), filter.Size, offset)
	var rows []struct {
		ID           uint64                    `db:"id"`
		ProblemID    uint64                    `db:"problem_id"`
		ProblemTitle string                    `db:"problem_title"`
		ExamTitle    *string                   `db:"exam_title"`
		ContextType  protocol.ContextType      `db:"context_type"`
		Status       protocol.SubmissionStatus `db:"status"`
		FinalVerdict *protocol.Verdict         `db:"final_verdict"`
		AcceptedAt   time.Time                 `db:"accepted_at"`
		Language     protocol.Language         `db:"language"`
	}
	if err := r.db.SelectContext(ctx, &rows, listQ, listArgs...); err != nil {
		return nil, 0, err
	}
	out := make([]submission.SubmissionListItemDTO, 0, len(rows))
	for _, row := range rows {
		out = append(out, submission.SubmissionListItemDTO{
			ID:           strconv.FormatUint(row.ID, 10),
			ProblemID:    strconv.FormatUint(row.ProblemID, 10),
			ProblemTitle: row.ProblemTitle,
			ExamTitle:    row.ExamTitle,
			ContextType:  row.ContextType,
			Status:       row.Status,
			Verdict:      row.FinalVerdict,
			AcceptedAt:   row.AcceptedAt.UTC(),
			Language:     row.Language,
		})
	}
	return out, total, nil
}

func (r *Repository) ClaimPendingBatch(ctx context.Context, token string, dbNow, leaseUntil time.Time, limit int) ([]submission.OutboxEvent, error) {
	const upd = `
		UPDATE outbox_event
		SET status = 'PUBLISHING', publish_token = ?, publish_lease_until = ?, publish_attempts = publish_attempts + 1
		WHERE (status = 'PENDING' AND next_publish_at <= ?)
			OR (status = 'PUBLISHING' AND publish_lease_until <= ?)
		ORDER BY id ASC
		LIMIT ?`
	res, err := r.db.ExecContext(ctx, upd, token, leaseUntil, dbNow, dbNow, limit)
	if err != nil {
		return nil, err
	}
	// ISSUE-016: UPDATE 影响 0 行时直接跳过后续 SELECT，消除每秒空扫
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return nil, nil
	}
	var events []submission.OutboxEvent
	err = r.db.SelectContext(ctx, &events, `
		SELECT id, judge_attempt_id, event_type, schema_version, status, publish_attempts, next_publish_at, publish_lease_until, publish_token, sent_at, created_at
		FROM outbox_event WHERE publish_token = ? AND status = 'PUBLISHING' ORDER BY id ASC`, token)
	return events, err
}

func (r *Repository) MarkSent(ctx context.Context, eventID uint64, token string, sentAt time.Time) error {
	_, err := r.db.ExecContext(ctx, `UPDATE outbox_event SET status = 'SENT', sent_at = ? WHERE id = ? AND publish_token = ? AND status = 'PUBLISHING'`,
		sentAt, eventID, token)
	return err
}

func (r *Repository) RescheduleOnError(ctx context.Context, eventID uint64, token string, nextPublishAt time.Time) error {
	_, err := r.db.ExecContext(ctx, `UPDATE outbox_event SET status = 'PENDING', next_publish_at = ?, publish_lease_until = NULL, publish_token = NULL WHERE id = ? AND publish_token = ?`,
		nextPublishAt, eventID, token)
	return err
}
