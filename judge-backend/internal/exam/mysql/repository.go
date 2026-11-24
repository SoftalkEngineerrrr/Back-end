package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/SoftalkEngineerrrr/Back-end/internal/exam"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// Repository 实现 exam.ExamRepository 与 exam.SubmissionQueryRepository（对应 §5.3.6-5.3.10）。
type Repository struct {
	db *sqlx.DB
}

// NewRepository 创建 exam MySQL 仓储。
func NewRepository(db *sqlx.DB) *Repository {
	return &Repository{db: db}
}

func (r *Repository) CreatePaper(ctx context.Context, tx *sqlx.Tx, p *exam.Paper) (uint64, error) {
	res, err := tx.ExecContext(ctx, `INSERT INTO paper (owner_id, title, status, revision) VALUES (?, ?, ?, 0)`,
		p.OwnerID, p.Title, p.Status)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	return uint64(id), err
}

func (r *Repository) LockPaperByID(ctx context.Context, tx *sqlx.Tx, paperID uint64) (*exam.Paper, error) {
	var p exam.Paper
	if err := tx.GetContext(ctx, &p, `SELECT id, owner_id, title, status, revision, created_at, sealed_at FROM paper WHERE id = ? FOR UPDATE`, paperID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, protocol.ErrNotFound
		}
		return nil, err
	}
	return &p, nil
}

func (r *Repository) ReplacePaperItems(ctx context.Context, tx *sqlx.Tx, paperID uint64, expectedRevision uint32, items []exam.PaperItem) error {
	res, err := tx.ExecContext(ctx, `UPDATE paper SET revision = revision + 1 WHERE id = ? AND status = 'DRAFT' AND revision = ?`, paperID, expectedRevision)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w: stale paper revision", protocol.ErrConflict)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM paper_item WHERE paper_id = ?`, paperID); err != nil {
		return err
	}
	for _, it := range items {
		if _, err := tx.ExecContext(ctx, `INSERT INTO paper_item (paper_id, problem_version_id, ordinal, full_score) VALUES (?, ?, ?, ?)`,
			paperID, it.ProblemVersionID, it.Ordinal, it.FullScore); err != nil {
			return err
		}
	}
	return nil
}

func (r *Repository) ListPaperItems(ctx context.Context, ext sqlx.QueryerContext, paperID uint64) ([]exam.PaperItem, error) {
	var items []exam.PaperItem
	err := sqlx.SelectContext(ctx, ext, &items,
		`SELECT id, paper_id, problem_version_id, ordinal, full_score FROM paper_item WHERE paper_id = ? ORDER BY ordinal ASC`, paperID)
	return items, err
}

func (r *Repository) CountDistinctProblemsInPaper(ctx context.Context, tx *sqlx.Tx, paperID uint64) (int, int, int, error) {
	const q = `
		SELECT
			COUNT(*) AS total,
			COUNT(DISTINCT pv.problem_id) AS distinct_problems,
			COALESCE(SUM(CASE WHEN pv.status = 'READY' THEN 1 ELSE 0 END), 0) AS ready_count
		FROM paper_item pi
		JOIN problem_version pv ON pv.id = pi.problem_version_id
		WHERE pi.paper_id = ?`
	var row struct {
		Total            int `db:"total"`
		DistinctProblems int `db:"distinct_problems"`
		ReadyCount       int `db:"ready_count"`
	}
	if err := tx.GetContext(ctx, &row, q, paperID); err != nil {
		return 0, 0, 0, err
	}
	return row.Total, row.DistinctProblems, row.ReadyCount, nil
}

func (r *Repository) SealPaper(ctx context.Context, tx *sqlx.Tx, paperID uint64, sealedAt time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE paper SET status = 'SEALED', sealed_at = ? WHERE id = ? AND status = 'DRAFT'`, sealedAt, paperID)
	return err
}

func (r *Repository) CreateExam(ctx context.Context, tx *sqlx.Tx, e *exam.Exam) (uint64, error) {
	res, err := tx.ExecContext(ctx, `
		INSERT INTO exam (owner_id, paper_id, title, state, start_at, end_at, environment_digest, allowed_languages, feedback_policy)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.OwnerID, e.PaperID, e.Title, e.State, e.StartAt, e.EndAt, e.EnvironmentDigest, e.AllowedLanguages, e.FeedbackPolicy)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	return uint64(id), err
}

func (r *Repository) FindExamByID(ctx context.Context, examID uint64) (*exam.Exam, error) {
	var e exam.Exam
	const q = `SELECT id, owner_id, paper_id, title, state, start_at, end_at, environment_digest, allowed_languages, feedback_policy, grades_published_at, created_at
		FROM exam WHERE id = ? LIMIT 1`
	if err := r.db.GetContext(ctx, &e, q, examID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, protocol.ErrNotFound
		}
		return nil, err
	}
	return &e, nil
}

func (r *Repository) LockExamByID(ctx context.Context, tx *sqlx.Tx, examID uint64) (*exam.Exam, error) {
	var e exam.Exam
	const q = `SELECT id, owner_id, paper_id, title, state, start_at, end_at, environment_digest, allowed_languages, feedback_policy, grades_published_at, created_at
		FROM exam WHERE id = ? FOR UPDATE`
	if err := tx.GetContext(ctx, &e, q, examID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, protocol.ErrNotFound
		}
		return nil, err
	}
	return &e, nil
}

func (r *Repository) ListExamsForUser(ctx context.Context, userID uint64, role protocol.UserRole) ([]exam.Exam, error) {
	const q = `
		SELECT DISTINCT e.id, e.owner_id, e.paper_id, e.title, e.state, e.start_at, e.end_at, e.environment_digest, e.allowed_languages, e.feedback_policy, e.grades_published_at, e.created_at
		FROM exam e
		LEFT JOIN exam_member m ON m.exam_id = e.id AND m.user_id = ?
		WHERE e.owner_id = ? OR m.user_id IS NOT NULL
		ORDER BY e.start_at DESC`
	var items []exam.Exam
	err := r.db.SelectContext(ctx, &items, q, userID, userID)
	return items, err
}

func (r *Repository) ReplaceExamMembers(ctx context.Context, tx *sqlx.Tx, examID uint64, userIDs []uint64) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM exam_member WHERE exam_id = ?`, examID); err != nil {
		return err
	}
	for _, uid := range userIDs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO exam_member (exam_id, user_id) VALUES (?, ?)`, examID, uid); err != nil {
			return err
		}
	}
	return nil
}

func (r *Repository) CountExamMembers(ctx context.Context, ext sqlx.QueryerContext, examID uint64) (int, error) {
	var cnt int
	err := sqlx.GetContext(ctx, ext, &cnt, `SELECT COUNT(*) FROM exam_member WHERE exam_id = ?`, examID)
	return cnt, err
}

func (r *Repository) IsExamMember(ctx context.Context, ext sqlx.QueryerContext, examID, userID uint64) (bool, error) {
	var cnt int
	err := sqlx.GetContext(ctx, ext, &cnt, `SELECT COUNT(*) FROM exam_member WHERE exam_id = ? AND user_id = ?`, examID, userID)
	return cnt > 0, err
}

func (r *Repository) MarkExamScheduled(ctx context.Context, tx *sqlx.Tx, examID uint64) error {
	_, err := tx.ExecContext(ctx, `UPDATE exam SET state = 'SCHEDULED' WHERE id = ? AND state = 'DRAFT'`, examID)
	return err
}

func (r *Repository) CancelExam(ctx context.Context, tx *sqlx.Tx, examID uint64) error {
	_, err := tx.ExecContext(ctx, `UPDATE exam SET state = 'CANCELED' WHERE id = ?`, examID)
	return err
}

func (r *Repository) UpsertExamRecordOnEnter(ctx context.Context, tx *sqlx.Tx, examID, userID uint64, joinedAt time.Time) (*exam.ExamRecord, error) {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO exam_record (exam_id, user_id, joined_at)
		VALUES (?, ?, ?)
		ON DUPLICATE KEY UPDATE joined_at = COALESCE(joined_at, VALUES(joined_at))`,
		examID, userID, joinedAt)
	if err != nil {
		return nil, err
	}
	return r.FindExamRecord(ctx, tx, examID, userID)
}

func (r *Repository) FindExamRecord(ctx context.Context, ext sqlx.QueryerContext, examID, userID uint64) (*exam.ExamRecord, error) {
	var rec exam.ExamRecord
	err := sqlx.GetContext(ctx, ext, &rec,
		`SELECT id, exam_id, user_id, joined_at, total_score, created_at FROM exam_record WHERE exam_id = ? AND user_id = ? LIMIT 1`,
		examID, userID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, protocol.ErrNotFound
		}
		return nil, err
	}
	return &rec, nil
}

func (r *Repository) FindExamProblemDetail(ctx context.Context, examID, problemID uint64) (*exam.ExamProblemDetail, error) {
	const q = `
		SELECT
			e.id AS exam_id,
			pi.id AS paper_item_id,
			pv.problem_id AS problem_id,
			pv.id AS problem_version_id,
			p.title AS title,
			pv.statement_md AS statement_md,
			pv.checker_type AS checker_type,
			pv.time_limit_ms AS time_limit_ms,
			pv.wall_limit_ms AS wall_limit_ms,
			pv.memory_limit_kb AS memory_limit_kb,
			pv.output_limit_bytes AS output_limit_bytes,
			pi.full_score AS full_score
		FROM exam e
		JOIN paper_item pi ON pi.paper_id = e.paper_id
		JOIN problem_version pv ON pv.id = pi.problem_version_id
		JOIN problem p ON p.id = pv.problem_id
		WHERE e.id = ? AND pv.problem_id = ?
		LIMIT 1`
	var detail exam.ExamProblemDetail
	if err := r.db.GetContext(ctx, &detail, q, examID, problemID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, protocol.ErrNotFound
		}
		return nil, err
	}
	const sampleQ = `
		SELECT ordinal, input_hash
		FROM test_case
		WHERE problem_version_id = ? AND is_sample = TRUE
		ORDER BY ordinal ASC`
	if err := r.db.SelectContext(ctx, &detail.Samples, sampleQ, detail.ProblemVersionID); err != nil {
		return nil, err
	}
	return &detail, nil
}

func (r *Repository) InsertMissingExamRecords(ctx context.Context, tx *sqlx.Tx, examID uint64) error {
	const q = `
		INSERT IGNORE INTO exam_record (exam_id, user_id, joined_at)
		SELECT exam_id, user_id, NULL FROM exam_member WHERE exam_id = ?`
	_, err := tx.ExecContext(ctx, q, examID)
	return err
}

func (r *Repository) ListExamRecords(ctx context.Context, ext sqlx.QueryerContext, examID uint64) ([]exam.ExamRecord, error) {
	var recs []exam.ExamRecord
	err := sqlx.SelectContext(ctx, ext, &recs, `SELECT id, exam_id, user_id, joined_at, total_score, created_at FROM exam_record WHERE exam_id = ?`, examID)
	return recs, err
}

func (r *Repository) UpdateRecordTotalScore(ctx context.Context, tx *sqlx.Tx, recordID uint64, totalScore string) error {
	_, err := tx.ExecContext(ctx, `UPDATE exam_record SET total_score = ? WHERE id = ?`, totalScore, recordID)
	return err
}

func (r *Repository) CloseExamWithGrades(ctx context.Context, tx *sqlx.Tx, examID uint64, publishedAt time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE exam SET state = 'CLOSED', grades_published_at = ? WHERE id = ?`, publishedAt, examID)
	return err
}

// CountPendingByExam 统计本场考试仍处于非终态（QUEUED/RUNNING/RETRY_WAIT）的提交数。
func (r *Repository) CountPendingByExam(ctx context.Context, ext sqlx.QueryerContext, examID uint64) (int64, error) {
	const q = `
		SELECT COUNT(*)
		FROM submission s
		JOIN exam_record er ON er.id = s.exam_record_id
		WHERE er.exam_id = ? AND s.status IN ('QUEUED', 'RUNNING', 'RETRY_WAIT')`
	var cnt int64
	err := sqlx.GetContext(ctx, ext, &cnt, q, examID)
	return cnt, err
}

// ListSystemErrorIDsByExam 返回本场考试尚未解决的 SYSTEM_ERROR 提交编号（阻止成绩发布，对应 BR-09、BR-13）。
func (r *Repository) ListSystemErrorIDsByExam(ctx context.Context, ext sqlx.QueryerContext, examID uint64) ([]uint64, error) {
	const q = `
		SELECT s.id
		FROM submission s
		JOIN exam_record er ON er.id = s.exam_record_id
		WHERE er.exam_id = ? AND s.status = 'FAILED' AND s.final_verdict = 'SYSTEM_ERROR'`
	var ids []uint64
	err := sqlx.SelectContext(ctx, ext, &ids, q, examID)
	return ids, err
}

// ListAcceptedRecordItems 基于 active_attempt 有效终态结果聚合本场考试 AC 的题项（对应 §5.4、BR-10、BR-15）。
func (r *Repository) ListAcceptedRecordItems(ctx context.Context, ext sqlx.QueryerContext, examID uint64) ([]exam.AcceptedRecordItem, error) {
	const q = `
		SELECT DISTINCT s.exam_record_id, s.paper_item_id
		FROM submission s
		JOIN exam_record er ON er.id = s.exam_record_id
		JOIN judge_attempt ja ON ja.id = s.active_attempt_id
		WHERE er.exam_id = ?
			AND s.context_type = 'EXAM'
			AND s.status = 'FINISHED'
			AND ja.status = 'SUCCEEDED'
			AND ja.verdict = 'AC'`
	var items []exam.AcceptedRecordItem
	err := sqlx.SelectContext(ctx, ext, &items, q, examID)
	return items, err
}
