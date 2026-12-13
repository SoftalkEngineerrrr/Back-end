package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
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

func (r *Repository) FindPaperByID(ctx context.Context, paperID uint64) (*exam.Paper, error) {
	var p exam.Paper
	if err := r.db.GetContext(ctx, &p, `SELECT id, owner_id, title, status, revision, created_at, sealed_at FROM paper WHERE id = ? LIMIT 1`, paperID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, protocol.ErrNotFound
		}
		return nil, err
	}
	return &p, nil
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

func (r *Repository) ListPapers(ctx context.Context, ownerID uint64, isAdmin bool, page, size int) ([]exam.PaperSummaryDTO, int64, error) {
	where := "WHERE 1=1"
	args := make([]any, 0, 2)
	if !isAdmin {
		where += " AND p.owner_id = ?"
		args = append(args, ownerID)
	}
	var total int64
	if err := r.db.GetContext(ctx, &total, `SELECT COUNT(*) FROM paper p `+where, args...); err != nil {
		return nil, 0, err
	}
	offset := (page - 1) * size
	q := `
		SELECT p.id, p.title, p.status, p.revision,
			(SELECT COUNT(*) FROM paper_item pi WHERE pi.paper_id = p.id) AS item_count,
			COALESCE(p.sealed_at, p.created_at) AS updated_at
		FROM paper p ` + where + `
		ORDER BY p.id DESC LIMIT ? OFFSET ?`
	listArgs := append(append([]any{}, args...), size, offset)
	var rows []struct {
		ID        uint64               `db:"id"`
		Title     string               `db:"title"`
		Status    protocol.PaperStatus `db:"status"`
		Revision  uint32               `db:"revision"`
		ItemCount int                  `db:"item_count"`
		UpdatedAt time.Time            `db:"updated_at"`
	}
	if err := r.db.SelectContext(ctx, &rows, q, listArgs...); err != nil {
		return nil, 0, err
	}
	out := make([]exam.PaperSummaryDTO, 0, len(rows))
	for _, row := range rows {
		out = append(out, exam.PaperSummaryDTO{
			ID:        strconv.FormatUint(row.ID, 10),
			Title:     row.Title,
			Status:    row.Status,
			Revision:  row.Revision,
			ItemCount: row.ItemCount,
			UpdatedAt: row.UpdatedAt.UTC(),
		})
	}
	return out, total, nil
}

func (r *Repository) ListPaperItemDetails(ctx context.Context, ext sqlx.QueryerContext, paperID uint64) ([]exam.PaperItemDetailDTO, error) {
	const q = `
		SELECT
			pi.problem_version_id, pv.problem_id, p.title, pi.ordinal,
			pi.full_score, pv.version_no, (pv.status = 'READY') AS ready
		FROM paper_item pi
		JOIN problem_version pv ON pv.id = pi.problem_version_id
		JOIN problem p ON p.id = pv.problem_id
		WHERE pi.paper_id = ?
		ORDER BY pi.ordinal ASC`
	var rows []struct {
		ProblemVersionID uint64 `db:"problem_version_id"`
		ProblemID        uint64 `db:"problem_id"`
		Title            string `db:"title"`
		Ordinal          uint16 `db:"ordinal"`
		FullScore        string `db:"full_score"`
		VersionNo        uint32 `db:"version_no"`
		Ready            bool   `db:"ready"`
	}
	if err := sqlx.SelectContext(ctx, ext, &rows, q, paperID); err != nil {
		return nil, err
	}
	out := make([]exam.PaperItemDetailDTO, 0, len(rows))
	for _, row := range rows {
		fs, err := strconv.ParseFloat(row.FullScore, 64)
		if err != nil {
			return nil, fmt.Errorf("parse paper item full_score %q: %w", row.FullScore, err)
		}
		out = append(out, exam.PaperItemDetailDTO{
			ProblemVersionID: strconv.FormatUint(row.ProblemVersionID, 10),
			ProblemID:        strconv.FormatUint(row.ProblemID, 10),
			Title:            row.Title,
			Ordinal:          row.Ordinal,
			FullScore:        fs,
			VersionNo:        row.VersionNo,
			Ready:            row.Ready,
		})
	}
	return out, nil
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

// VerifyProblemVersionsAccessible 批量校验所有 problemVersionId 存在、所属题目 ACTIVE 且对当前教师合法可见（ISSUE-004）。
func (r *Repository) VerifyProblemVersionsAccessible(ctx context.Context, ext sqlx.QueryerContext, actorID uint64, isAdmin bool, versionIDs []uint64) error {
	if len(versionIDs) == 0 {
		return nil
	}
	query, args, err := sqlx.In(`
		SELECT pv.id, p.owner_id, p.visibility, p.status
		FROM problem_version pv
		JOIN problem p ON p.id = pv.problem_id
		WHERE pv.id IN (?)`, versionIDs)
	if err != nil {
		return err
	}
	var rows []struct {
		ID         uint64                     `db:"id"`
		OwnerID    uint64                     `db:"owner_id"`
		Visibility protocol.ProblemVisibility `db:"visibility"`
		Status     protocol.ProblemStatus     `db:"status"`
	}
	if err := sqlx.SelectContext(ctx, ext, &rows, query, args...); err != nil {
		return err
	}
	if len(rows) != len(versionIDs) {
		return protocol.ErrNotFound
	}
	for _, row := range rows {
		if row.Status != protocol.ProblemActive {
			return protocol.ErrNotFound
		}
		if !isAdmin && row.Visibility != protocol.VisibilityPublic && row.OwnerID != actorID {
			return protocol.ErrNotFound
		}
	}
	return nil
}

// ListPaperProblemAudits 一次查询试卷全部题目的归属、可见性、就绪状态与分值，供发布预检与发布考试复核（ISSUE-004/006/007）。
func (r *Repository) ListPaperProblemAudits(ctx context.Context, ext sqlx.QueryerContext, paperID uint64) ([]exam.PaperProblemAudit, error) {
	const q = `
		SELECT
			pi.problem_version_id,
			pv.problem_id,
			p.owner_id,
			p.visibility,
			p.status AS problem_status,
			pv.status AS version_status,
			pi.full_score
		FROM paper_item pi
		JOIN problem_version pv ON pv.id = pi.problem_version_id
		JOIN problem p ON p.id = pv.problem_id
		WHERE pi.paper_id = ?
		ORDER BY pi.ordinal ASC`
	var audits []exam.PaperProblemAudit
	err := sqlx.SelectContext(ctx, ext, &audits, q, paperID)
	return audits, err
}

func (r *Repository) ListPaperItems(ctx context.Context, ext sqlx.QueryerContext, paperID uint64) ([]exam.PaperItem, error) {
	var items []exam.PaperItem
	err := sqlx.SelectContext(ctx, ext, &items,
		`SELECT id, paper_id, problem_version_id, ordinal, full_score FROM paper_item WHERE paper_id = ? ORDER BY ordinal ASC`, paperID)
	return items, err
}

func (r *Repository) CountDistinctProblemsInPaper(ctx context.Context, ext sqlx.QueryerContext, paperID uint64) (int, int, int, error) {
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
	if err := sqlx.GetContext(ctx, ext, &row, q, paperID); err != nil {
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

func (r *Repository) ListExamSummariesForUser(ctx context.Context, userID uint64, role protocol.UserRole, teacherOnly bool, dbNow time.Time, page, size int) ([]exam.ExamSummaryDTO, int64, error) {
	where := "WHERE (e.owner_id = ? OR (m.user_id IS NOT NULL AND e.state <> 'DRAFT'))"
	args := []any{userID, userID}
	if role == protocol.RoleAdmin {
		where = "WHERE 1=1"
		args = []any{userID}
	} else if teacherOnly {
		where = "WHERE e.owner_id = ?"
		args = []any{userID, userID}
	}
	countQ := `SELECT COUNT(DISTINCT e.id) FROM exam e LEFT JOIN exam_member m ON m.exam_id = e.id AND m.user_id = ? ` + where
	var total int64
	if err := r.db.GetContext(ctx, &total, countQ, args...); err != nil {
		return nil, 0, err
	}
	offset := (page - 1) * size
	q := `
		SELECT
			e.id, e.owner_id, e.title, e.state, e.start_at, e.end_at,
			pa.title AS paper_title, u.display_name AS owner_name,
			(SELECT COUNT(*) FROM exam_member em WHERE em.exam_id = e.id) AS member_count,
			(m.user_id IS NOT NULL) AS is_member
		FROM exam e
		JOIN paper pa ON pa.id = e.paper_id
		JOIN app_user u ON u.id = e.owner_id
		LEFT JOIN exam_member m ON m.exam_id = e.id AND m.user_id = ? ` + where + `
		ORDER BY e.start_at DESC, e.id DESC
		LIMIT ? OFFSET ?`
	listArgs := append(append([]any{}, args...), size, offset)
	var rows []struct {
		ID          uint64             `db:"id"`
		OwnerID     uint64             `db:"owner_id"`
		Title       string             `db:"title"`
		State       protocol.ExamState `db:"state"`
		StartAt     time.Time          `db:"start_at"`
		EndAt       time.Time          `db:"end_at"`
		PaperTitle  string             `db:"paper_title"`
		OwnerName   string             `db:"owner_name"`
		MemberCount int                `db:"member_count"`
		IsMember    bool               `db:"is_member"`
	}
	if err := r.db.SelectContext(ctx, &rows, q, listArgs...); err != nil {
		return nil, 0, err
	}
	out := make([]exam.ExamSummaryDTO, 0, len(rows))
	for _, row := range rows {
		eObj := exam.Exam{State: row.State, StartAt: row.StartAt, EndAt: row.EndAt}
		var mc *int
		if role == protocol.RoleAdmin || row.OwnerID == userID {
			v := row.MemberCount
			mc = &v
		}
		out = append(out, exam.ExamSummaryDTO{
			ID:          strconv.FormatUint(row.ID, 10),
			Title:       row.Title,
			State:       eObj.EffectiveState(dbNow),
			StartAt:     row.StartAt.UTC(),
			EndAt:       row.EndAt.UTC(),
			PaperTitle:  row.PaperTitle,
			OwnerName:   row.OwnerName,
			MemberCount: mc,
			IsMember:    row.IsMember,
		})
	}
	return out, total, nil
}

func (r *Repository) FindExamMeta(ctx context.Context, examID uint64) (string, string, int, error) {
	const q = `
		SELECT pa.title AS paper_title, u.display_name AS owner_name,
			(SELECT COUNT(*) FROM exam_member em WHERE em.exam_id = e.id) AS member_count
		FROM exam e
		JOIN paper pa ON pa.id = e.paper_id
		JOIN app_user u ON u.id = e.owner_id
		WHERE e.id = ? LIMIT 1`
	var row struct {
		PaperTitle  string `db:"paper_title"`
		OwnerName   string `db:"owner_name"`
		MemberCount int    `db:"member_count"`
	}
	if err := r.db.GetContext(ctx, &row, q, examID); err != nil {
		return "", "", 0, err
	}
	return row.PaperTitle, row.OwnerName, row.MemberCount, nil
}

func (r *Repository) ListExamMembers(ctx context.Context, ext sqlx.QueryerContext, examID uint64) ([]exam.ExamMemberDTO, error) {
	const q = `
		SELECT u.id AS user_id, u.display_name, u.username, er.joined_at
		FROM exam_member em
		JOIN app_user u ON u.id = em.user_id
		LEFT JOIN exam_record er ON er.exam_id = em.exam_id AND er.user_id = em.user_id
		WHERE em.exam_id = ?
		ORDER BY u.id ASC`
	var rows []struct {
		UserID      uint64     `db:"user_id"`
		DisplayName string     `db:"display_name"`
		Username    string     `db:"username"`
		JoinedAt    *time.Time `db:"joined_at"`
	}
	if err := sqlx.SelectContext(ctx, ext, &rows, q, examID); err != nil {
		return nil, err
	}
	out := make([]exam.ExamMemberDTO, 0, len(rows))
	for _, row := range rows {
		var jt *time.Time
		if row.JoinedAt != nil {
			t := row.JoinedAt.UTC()
			jt = &t
		}
		out = append(out, exam.ExamMemberDTO{
			UserID:      strconv.FormatUint(row.UserID, 10),
			DisplayName: row.DisplayName,
			Username:    row.Username,
			JoinedAt:    jt,
		})
	}
	return out, nil
}

func (r *Repository) ListExamProblemsForViewer(ctx context.Context, examID, userID uint64) ([]exam.ExamProblemSummaryDTO, error) {
	const q = `
		SELECT
			pv.problem_id, pi.ordinal, pi.full_score, p.title, pv.version_no, pv.difficulty,
			(SELECT COUNT(*)
			 FROM submission s
			 JOIN exam_record er ON er.id = s.exam_record_id
			 WHERE er.exam_id = e.id AND er.user_id = ? AND s.paper_item_id = pi.id) AS submission_count
		FROM exam e
		JOIN paper_item pi ON pi.paper_id = e.paper_id
		JOIN problem_version pv ON pv.id = pi.problem_version_id
		JOIN problem p ON p.id = pv.problem_id
		WHERE e.id = ?
		ORDER BY pi.ordinal ASC`
	var rows []struct {
		ProblemID       uint64              `db:"problem_id"`
		Ordinal         uint16              `db:"ordinal"`
		FullScore       string              `db:"full_score"`
		Title           string              `db:"title"`
		VersionNo       uint32              `db:"version_no"`
		Difficulty      protocol.Difficulty `db:"difficulty"`
		SubmissionCount int                 `db:"submission_count"`
	}
	if err := r.db.SelectContext(ctx, &rows, q, userID, examID); err != nil {
		return nil, err
	}
	out := make([]exam.ExamProblemSummaryDTO, 0, len(rows))
	for _, row := range rows {
		fs, err := strconv.ParseFloat(row.FullScore, 64)
		if err != nil {
			return nil, fmt.Errorf("parse exam problem full_score %q: %w", row.FullScore, err)
		}
		out = append(out, exam.ExamProblemSummaryDTO{
			ProblemID:       strconv.FormatUint(row.ProblemID, 10),
			Ordinal:         row.Ordinal,
			FullScore:       fs,
			Title:           row.Title,
			VersionNo:       row.VersionNo,
			Difficulty:      row.Difficulty,
			SubmissionCount: row.SubmissionCount,
		})
	}
	return out, nil
}

// VerifyActiveUsersExist 校验所有待导入考生账号均存在且处于 ACTIVE 状态，避免触发外键 500（ISSUE-004/BE-16）。
func (r *Repository) VerifyActiveUsersExist(ctx context.Context, ext sqlx.QueryerContext, userIDs []uint64) error {
	unique := make([]uint64, 0, len(userIDs))
	seen := make(map[uint64]struct{}, len(userIDs))
	for _, uid := range userIDs {
		if _, dup := seen[uid]; dup {
			continue
		}
		seen[uid] = struct{}{}
		unique = append(unique, uid)
	}
	if len(unique) == 0 {
		return fmt.Errorf("%w: exam members cannot be empty", protocol.ErrValidation)
	}
	query, args, err := sqlx.In(`SELECT COUNT(*) FROM app_user WHERE id IN (?) AND status = 'ACTIVE'`, unique)
	if err != nil {
		return err
	}
	var cnt int
	if err := sqlx.GetContext(ctx, ext, &cnt, query, args...); err != nil {
		return err
	}
	if cnt != len(unique) {
		return fmt.Errorf("%w: one or more exam member userIds do not exist or are disabled", protocol.ErrValidation)
	}
	return nil
}

func (r *Repository) ReplaceExamMembers(ctx context.Context, tx *sqlx.Tx, examID uint64, userIDs []uint64) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM exam_member WHERE exam_id = ?`, examID); err != nil {
		return err
	}
	seen := make(map[uint64]struct{}, len(userIDs))
	for _, uid := range userIDs {
		if _, dup := seen[uid]; dup {
			continue
		}
		seen[uid] = struct{}{}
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
			pv.version_no AS version_no,
			p.title AS title,
			pv.statement_md AS statement_md,
			pv.difficulty AS difficulty,
			pv.checker_type AS checker_type,
			pv.time_limit_ms AS time_limit_ms,
			pv.wall_limit_ms AS wall_limit_ms,
			pv.memory_limit_kb AS memory_limit_kb,
			pv.output_limit_bytes AS output_limit_bytes,
			pi.full_score AS full_score,
			CAST(e.allowed_languages AS CHAR) AS allowed_languages,
			u.display_name AS owner_name
		FROM exam e
		JOIN paper_item pi ON pi.paper_id = e.paper_id
		JOIN problem_version pv ON pv.id = pi.problem_version_id
		JOIN problem p ON p.id = pv.problem_id
		JOIN app_user u ON u.id = p.owner_id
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
		SELECT ordinal, input_key, expected_key, input_hash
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

func (r *Repository) ListPendingSubmissionIDsByExam(ctx context.Context, ext sqlx.QueryerContext, examID uint64) ([]uint64, error) {
	const q = `
		SELECT s.id
		FROM submission s
		JOIN exam_record er ON er.id = s.exam_record_id
		WHERE er.exam_id = ? AND s.status IN ('QUEUED', 'RUNNING', 'RETRY_WAIT')
		ORDER BY s.id ASC`
	var ids []uint64
	err := sqlx.SelectContext(ctx, ext, &ids, q, examID)
	return ids, err
}

func (r *Repository) ListSystemErrorIDsByExam(ctx context.Context, ext sqlx.QueryerContext, examID uint64) ([]uint64, error) {
	const q = `
		SELECT s.id
		FROM submission s
		JOIN exam_record er ON er.id = s.exam_record_id
		WHERE er.exam_id = ? AND s.status = 'FAILED' AND s.final_verdict = 'SYSTEM_ERROR'
		ORDER BY s.id ASC`
	var ids []uint64
	err := sqlx.SelectContext(ctx, ext, &ids, q, examID)
	return ids, err
}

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

func (r *Repository) ListMemberSubmissionStats(ctx context.Context, ext sqlx.QueryerContext, examID uint64) ([]exam.MemberSubmissionStat, error) {
	const q = `
		SELECT
			er.user_id,
			COUNT(s.id) AS submitted_count,
			COALESCE(SUM(CASE WHEN s.status IN ('QUEUED', 'RUNNING', 'RETRY_WAIT') THEN 1 ELSE 0 END), 0) AS pending_count,
			COALESCE(SUM(CASE WHEN s.status = 'FAILED' AND s.final_verdict = 'SYSTEM_ERROR' THEN 1 ELSE 0 END), 0) AS system_error_count
		FROM exam_record er
		LEFT JOIN submission s ON s.exam_record_id = er.id
		WHERE er.exam_id = ?
		GROUP BY er.user_id`
	var stats []exam.MemberSubmissionStat
	err := sqlx.SelectContext(ctx, ext, &stats, q, examID)
	return stats, err
}

func (r *Repository) ListStudentItemVerdicts(ctx context.Context, ext sqlx.QueryerContext, examID, userID uint64) ([]exam.StudentItemVerdict, error) {
	const q = `
		SELECT s.paper_item_id, s.id AS submission_id, s.final_verdict AS verdict
		FROM submission s
		JOIN exam_record er ON er.id = s.exam_record_id
		WHERE er.exam_id = ? AND er.user_id = ? AND s.paper_item_id IS NOT NULL
		ORDER BY (CASE WHEN s.final_verdict = 'AC' THEN 0 ELSE 1 END), s.id DESC`
	var rows []exam.StudentItemVerdict
	err := sqlx.SelectContext(ctx, ext, &rows, q, examID, userID)
	return rows, err
}
