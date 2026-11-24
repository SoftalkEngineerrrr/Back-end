package mysql

import (
	"context"
	"database/sql"
	"errors"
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

// LockUserAndGuardForSubmit 严格按锁序锁定 app_user 行与 system_guard 单行，并统计非终态任务数（对应 §4.8.1、§5.3.16）。
func (r *Repository) LockUserAndGuardForSubmit(ctx context.Context, tx *sqlx.Tx, userID uint64) (*time.Time, int, int, int, error) {
	var lastSubmitAt *time.Time
	if err := tx.GetContext(ctx, &lastSubmitAt, `SELECT last_submit_at FROM app_user WHERE id = ? FOR UPDATE`, userID); err != nil {
		return nil, 0, 0, 0, err
	}
	var maxPending int
	if err := tx.GetContext(ctx, &maxPending, `SELECT max_pending FROM system_guard WHERE id = 1 FOR UPDATE`); err != nil {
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
		// 练习上下文：锁定题目与当前 READY 版本（对应 BR-03）
		const q = `
			SELECT p.visibility, p.status AS p_status, p.owner_id, pv.id AS version_id, pv.status AS v_status, pv.content_hash
			FROM problem p
			LEFT JOIN problem_version pv ON pv.id = p.current_version_id
			WHERE p.id = ?
			FOR UPDATE`
		var row struct {
			Visibility  protocol.ProblemVisibility `db:"visibility"`
			PStatus     protocol.ProblemStatus     `db:"p_status"`
			OwnerID     uint64                     `db:"owner_id"`
			VersionID   *uint64                    `db:"version_id"`
			VStatus     *protocol.VersionStatus    `db:"v_status"`
			ContentHash *string                    `db:"content_hash"`
		}
		if err := tx.GetContext(ctx, &row, q, cmd.ProblemID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return &submission.ResolvedContext{HasProblemAccess: false}, nil
			}
			return nil, err
		}
		hasAccess := row.VersionID != nil && row.VStatus != nil && *row.VStatus == protocol.VersionReady &&
			row.PStatus == protocol.ProblemActive && (row.Visibility == protocol.VisibilityPublic || row.OwnerID == userID)
		if !hasAccess || row.ContentHash == nil {
			return &submission.ResolvedContext{HasProblemAccess: false}, nil
		}
		return &submission.ResolvedContext{
			ContextType:        protocol.ContextPractice,
			ProblemVersionID:   *row.VersionID,
			VersionContentHash: *row.ContentHash,
			EnvironmentDigest:  r.trustedEnvDigest,
			HasProblemAccess:   true,
		}, nil
	}

	// 考试上下文：按锁序锁定 exam -> paper_item -> problem_version（对应 §4.8.1）
	const examQ = `SELECT id, paper_id, state, start_at, end_at, environment_digest FROM exam WHERE id = ? FOR UPDATE`
	var ex struct {
		ID                uint64             `db:"id"`
		PaperID           uint64             `db:"paper_id"`
		State             protocol.ExamState `db:"state"`
		StartAt           time.Time          `db:"start_at"`
		EndAt             time.Time          `db:"end_at"`
		EnvironmentDigest string             `db:"environment_digest"`
	}
	if err := tx.GetContext(ctx, &ex, examQ, *cmd.ExamID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return &submission.ResolvedContext{HasProblemAccess: false}, nil
		}
		return nil, err
	}
	var memberCnt int
	if err := tx.GetContext(ctx, &memberCnt, `SELECT COUNT(*) FROM exam_member WHERE exam_id = ? AND user_id = ?`, ex.ID, userID); err != nil {
		return nil, err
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
	windowOpen := (ex.State == protocol.ExamScheduled || ex.State == protocol.ExamRunning) &&
		!dbNow.Before(ex.StartAt) && dbNow.Before(ex.EndAt)

	return &submission.ResolvedContext{
		ContextType:        protocol.ContextExam,
		ProblemVersionID:   item.VersionID,
		VersionContentHash: *item.ContentHash,
		EnvironmentDigest:  ex.EnvironmentDigest,
		ExamID:             &ex.ID,
		PaperItemID:        &item.PaperItemID,
		HasProblemAccess:   true,
		IsExamMember:       memberCnt > 0,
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

func (r *Repository) FindViewDetail(ctx context.Context, submissionID uint64) (*submission.SubmissionViewRecord, error) {
	const q = `
		SELECT s.*, e.owner_id AS exam_owner_id, ja.phase AS active_phase, ja.compile_log
		FROM submission s
		LEFT JOIN exam_record er ON er.id = s.exam_record_id
		LEFT JOIN exam e ON e.id = er.exam_id
		LEFT JOIN judge_attempt ja ON ja.id = s.active_attempt_id
		WHERE s.id = ?
		LIMIT 1`
	var row struct {
		submission.Submission
		ExamOwnerID *uint64              `db:"exam_owner_id"`
		ActivePhase *protocol.JudgePhase `db:"active_phase"`
		CompileLog  *string              `db:"compile_log"`
	}
	if err := r.db.GetContext(ctx, &row, q, submissionID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, protocol.ErrNotFound
		}
		return nil, err
	}
	out := &submission.SubmissionViewRecord{
		Submission:  row.Submission,
		ExamOwnerID: row.ExamOwnerID,
		ActivePhase: row.ActivePhase,
		CompileLog:  row.CompileLog,
	}
	if row.ActiveAttemptID != nil {
		const caseQ = `
			SELECT tc.ordinal, tc.is_sample, cr.verdict, cr.cpu_ms, cr.wall_ms, cr.memory_kb, cr.sample_output_preview
			FROM case_result cr
			JOIN test_case tc ON tc.id = cr.test_case_id
			WHERE cr.judge_attempt_id = ?
			ORDER BY tc.ordinal ASC`
		var cases []struct {
			Ordinal             uint16           `db:"ordinal"`
			IsSample            bool             `db:"is_sample"`
			Verdict             protocol.Verdict `db:"verdict"`
			CPUMS               uint32           `db:"cpu_ms"`
			WallMS              uint32           `db:"wall_ms"`
			MemoryKB            uint32           `db:"memory_kb"`
			SampleOutputPreview *string          `db:"sample_output_preview"`
		}
		if err := r.db.SelectContext(ctx, &cases, caseQ, *row.ActiveAttemptID); err == nil {
			for _, c := range cases {
				out.Cases = append(out.Cases, submission.CaseResultView{
					Ordinal:             c.Ordinal,
					IsSample:            c.IsSample,
					Verdict:             c.Verdict,
					CPUMS:               c.CPUMS,
					WallMS:              c.WallMS,
					MemoryKB:            c.MemoryKB,
					SampleOutputPreview: c.SampleOutputPreview,
				})
			}
		}
	}
	return out, nil
}

func (r *Repository) ListViews(ctx context.Context, filter submission.ListFilter) ([]submission.SubmissionViewRecord, int64, error) {
	offset := (filter.Page - 1) * filter.Size
	const countQ = `SELECT COUNT(*) FROM submission WHERE user_id = ?`
	var total int64
	if err := r.db.GetContext(ctx, &total, countQ, filter.ViewerUserID); err != nil {
		return nil, 0, err
	}
	const q = `SELECT id, user_id, context_type, problem_version_id, exam_record_id, paper_item_id, language,
		environment_digest, version_content_hash, status, active_attempt_id, final_verdict, accepted_at, finished_at, updated_at
		FROM submission WHERE user_id = ? ORDER BY id DESC LIMIT ? OFFSET ?`
	var subs []submission.Submission
	if err := r.db.SelectContext(ctx, &subs, q, filter.ViewerUserID, filter.Size, offset); err != nil {
		return nil, 0, err
	}
	out := make([]submission.SubmissionViewRecord, 0, len(subs))
	for _, s := range subs {
		out = append(out, submission.SubmissionViewRecord{Submission: s})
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
	if _, err := r.db.ExecContext(ctx, upd, token, leaseUntil, dbNow, dbNow, limit); err != nil {
		return nil, err
	}
	var events []submission.OutboxEvent
	err := r.db.SelectContext(ctx, &events, `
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
