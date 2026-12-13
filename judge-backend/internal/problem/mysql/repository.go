package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/SoftalkEngineerrrr/Back-end/internal/problem"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// Repository 实现 problem.ProblemRepository（对应 §5.3.3-5.3.5）。
type Repository struct {
	db *sqlx.DB
}

// NewRepository 创建 problem MySQL 仓储。
func NewRepository(db *sqlx.DB) *Repository {
	return &Repository{db: db}
}

func escapeLike(raw string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(raw)
}

func (r *Repository) ListPublic(ctx context.Context, filter problem.ProblemFilter) ([]problem.Problem, int64, error) {
	where := "WHERE p.visibility = 'PUBLIC' AND p.status = 'ACTIVE' AND p.current_version_id IS NOT NULL"
	args := make([]any, 0, 4)
	if kw := strings.TrimSpace(filter.Keyword); kw != "" {
		where += " AND p.title LIKE ? ESCAPE '\\\\'"
		args = append(args, "%"+escapeLike(kw)+"%")
	}
	if filter.Difficulty != nil && *filter.Difficulty != "" {
		where += " AND pv.difficulty = ?"
		args = append(args, *filter.Difficulty)
	}
	countQ := `SELECT COUNT(*) FROM problem p JOIN problem_version pv ON pv.id = p.current_version_id ` + where
	var total int64
	if err := r.db.GetContext(ctx, &total, countQ, args...); err != nil {
		return nil, 0, err
	}
	offset := (filter.Page - 1) * filter.Size
	listQ := `SELECT p.id, p.title, p.owner_id, p.visibility, p.status, p.current_version_id, p.created_at
		FROM problem p
		JOIN problem_version pv ON pv.id = p.current_version_id ` + where + `
		ORDER BY p.id ASC LIMIT ? OFFSET ?`
	listArgs := append(append([]any{}, args...), filter.Size, offset)
	var items []problem.Problem
	if err := r.db.SelectContext(ctx, &items, listQ, listArgs...); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

func (r *Repository) ListPublicSummaries(ctx context.Context, filter problem.ProblemFilter) ([]problem.ProblemSummaryDTO, int64, error) {
	where := "WHERE p.visibility = 'PUBLIC' AND p.status = 'ACTIVE' AND p.current_version_id IS NOT NULL"
	args := make([]any, 0, 4)
	if kw := strings.TrimSpace(filter.Keyword); kw != "" {
		where += " AND p.title LIKE ? ESCAPE '\\\\'"
		args = append(args, "%"+escapeLike(kw)+"%")
	}
	if filter.Difficulty != nil && *filter.Difficulty != "" {
		where += " AND pv.difficulty = ?"
		args = append(args, *filter.Difficulty)
	}
	countQ := `SELECT COUNT(*) FROM problem p JOIN problem_version pv ON pv.id = p.current_version_id ` + where
	var total int64
	if err := r.db.GetContext(ctx, &total, countQ, args...); err != nil {
		return nil, 0, err
	}
	offset := (filter.Page - 1) * filter.Size
	listQ := `
		SELECT
			p.id, p.title, p.visibility, p.status,
			pv.difficulty, pv.version_no AS current_version_no,
			u.display_name AS owner_name,
			COALESCE(pv.ready_at, pv.created_at, p.created_at) AS updated_at
		FROM problem p
		JOIN problem_version pv ON pv.id = p.current_version_id
		JOIN app_user u ON u.id = p.owner_id ` + where + `
		ORDER BY p.id ASC LIMIT ? OFFSET ?`
	listArgs := append(append([]any{}, args...), filter.Size, offset)
	var rows []struct {
		ID               uint64                     `db:"id"`
		Title            string                     `db:"title"`
		Visibility       protocol.ProblemVisibility `db:"visibility"`
		Status           protocol.ProblemStatus     `db:"status"`
		Difficulty       protocol.Difficulty        `db:"difficulty"`
		CurrentVersionNo uint32                     `db:"current_version_no"`
		OwnerName        string                     `db:"owner_name"`
		UpdatedAt        time.Time                  `db:"updated_at"`
	}
	if err := r.db.SelectContext(ctx, &rows, listQ, listArgs...); err != nil {
		return nil, 0, err
	}
	out := make([]problem.ProblemSummaryDTO, 0, len(rows))
	for _, row := range rows {
		verNo := row.CurrentVersionNo
		out = append(out, problem.ProblemSummaryDTO{
			ID:               strconv.FormatUint(row.ID, 10),
			Title:            row.Title,
			Visibility:       row.Visibility,
			Status:           row.Status,
			Difficulty:       row.Difficulty,
			CurrentVersionNo: &verNo,
			OwnerName:        row.OwnerName,
			UpdatedAt:        row.UpdatedAt.UTC(),
		})
	}
	return out, total, nil
}

func (r *Repository) ListTeacherSummaries(ctx context.Context, ownerID uint64, isAdmin bool, filter problem.ProblemFilter) ([]problem.ProblemSummaryDTO, int64, error) {
	where := "WHERE 1=1"
	args := make([]any, 0, 4)
	if !isAdmin {
		where += " AND p.owner_id = ?"
		args = append(args, ownerID)
	}
	if kw := strings.TrimSpace(filter.Keyword); kw != "" {
		where += " AND p.title LIKE ? ESCAPE '\\\\'"
		args = append(args, "%"+escapeLike(kw)+"%")
	}
	if filter.Difficulty != nil && *filter.Difficulty != "" {
		where += " AND COALESCE(lv.difficulty, cv.difficulty, 'MEDIUM') = ?"
		args = append(args, *filter.Difficulty)
	}
	fromJoin := `
		FROM problem p
		JOIN app_user u ON u.id = p.owner_id
		LEFT JOIN problem_version cv ON cv.id = p.current_version_id
		LEFT JOIN problem_version lv ON lv.id = (
			SELECT v2.id FROM problem_version v2 WHERE v2.problem_id = p.id ORDER BY v2.version_no DESC LIMIT 1
		) `
	countQ := `SELECT COUNT(*) ` + fromJoin + where
	var total int64
	if err := r.db.GetContext(ctx, &total, countQ, args...); err != nil {
		return nil, 0, err
	}
	offset := (filter.Page - 1) * filter.Size
	listQ := `
		SELECT
			p.id, p.title, p.visibility, p.status,
			COALESCE(lv.difficulty, cv.difficulty, 'MEDIUM') AS difficulty,
			cv.version_no AS current_version_no,
			u.display_name AS owner_name,
			COALESCE(lv.ready_at, lv.created_at, p.created_at) AS updated_at,
			lv.id AS latest_version_id ` + fromJoin + where + `
		ORDER BY p.id DESC LIMIT ? OFFSET ?`
	listArgs := append(append([]any{}, args...), filter.Size, offset)
	var rows []struct {
		ID               uint64                     `db:"id"`
		Title            string                     `db:"title"`
		Visibility       protocol.ProblemVisibility `db:"visibility"`
		Status           protocol.ProblemStatus     `db:"status"`
		Difficulty       protocol.Difficulty        `db:"difficulty"`
		CurrentVersionNo *uint32                    `db:"current_version_no"`
		OwnerName        string                     `db:"owner_name"`
		UpdatedAt        time.Time                  `db:"updated_at"`
		LatestVersionID  *uint64                    `db:"latest_version_id"`
	}
	if err := r.db.SelectContext(ctx, &rows, listQ, listArgs...); err != nil {
		return nil, 0, err
	}
	out := make([]problem.ProblemSummaryDTO, 0, len(rows))
	for _, row := range rows {
		var latestStr *string
		if row.LatestVersionID != nil {
			s := strconv.FormatUint(*row.LatestVersionID, 10)
			latestStr = &s
		}
		out = append(out, problem.ProblemSummaryDTO{
			ID:               strconv.FormatUint(row.ID, 10),
			Title:            row.Title,
			Visibility:       row.Visibility,
			Status:           row.Status,
			Difficulty:       row.Difficulty,
			CurrentVersionNo: row.CurrentVersionNo,
			OwnerName:        row.OwnerName,
			UpdatedAt:        row.UpdatedAt.UTC(),
			LatestVersionID:  latestStr,
		})
	}
	return out, total, nil
}

func (r *Repository) ListReadyVersions(ctx context.Context, ownerID uint64, isAdmin bool) ([]problem.ReadyVersionOptionDTO, error) {
	where := "WHERE v.status = 'READY' AND p.status = 'ACTIVE'"
	args := make([]any, 0, 1)
	if !isAdmin {
		where += " AND (p.owner_id = ? OR p.visibility = 'PUBLIC')"
		args = append(args, ownerID)
	}
	q := `
		SELECT v.id AS version_id, p.id AS problem_id, p.title, v.version_no, v.difficulty
		FROM problem_version v
		JOIN problem p ON p.id = v.problem_id ` + where + `
		ORDER BY p.id ASC, v.version_no DESC`
	var rows []struct {
		VersionID  uint64              `db:"version_id"`
		ProblemID  uint64              `db:"problem_id"`
		Title      string              `db:"title"`
		VersionNo  uint32              `db:"version_no"`
		Difficulty protocol.Difficulty `db:"difficulty"`
	}
	if err := r.db.SelectContext(ctx, &rows, q, args...); err != nil {
		return nil, err
	}
	out := make([]problem.ReadyVersionOptionDTO, 0, len(rows))
	for _, row := range rows {
		out = append(out, problem.ReadyVersionOptionDTO{
			VersionID:  strconv.FormatUint(row.VersionID, 10),
			ProblemID:  strconv.FormatUint(row.ProblemID, 10),
			Title:      row.Title,
			VersionNo:  row.VersionNo,
			Difficulty: row.Difficulty,
		})
	}
	return out, nil
}

func (r *Repository) FindOwnerDisplayName(ctx context.Context, ownerID uint64) (string, error) {
	var name string
	if err := r.db.GetContext(ctx, &name, `SELECT display_name FROM app_user WHERE id = ? LIMIT 1`, ownerID); err != nil {
		return "课程组", nil
	}
	return name, nil
}

func (r *Repository) FindValidationNote(ctx context.Context, submissionID uint64) (*string, error) {
	var row struct {
		Status       protocol.SubmissionStatus `db:"status"`
		FinalVerdict *protocol.Verdict         `db:"final_verdict"`
	}
	if err := r.db.GetContext(ctx, &row, `SELECT status, final_verdict FROM submission WHERE id = ? LIMIT 1`, submissionID); err != nil {
		return nil, nil
	}
	var note string
	if row.FinalVerdict != nil {
		if *row.FinalVerdict == protocol.VerdictAC {
			note = fmt.Sprintf("参考程序校验通过（提交 #%d：AC）", submissionID)
		} else {
			note = fmt.Sprintf("参考程序校验未通过（提交 #%d：%s），版本已退回草稿", submissionID, *row.FinalVerdict)
		}
	} else {
		note = fmt.Sprintf("校验任务 #%d 状态：%s", submissionID, row.Status)
	}
	return &note, nil
}

func (r *Repository) FindProblemByID(ctx context.Context, problemID uint64) (*problem.Problem, error) {
	const q = `SELECT id, title, owner_id, visibility, status, current_version_id, created_at FROM problem WHERE id = ? LIMIT 1`
	var p problem.Problem
	if err := r.db.GetContext(ctx, &p, q, problemID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, protocol.ErrNotFound
		}
		return nil, err
	}
	return &p, nil
}

func (r *Repository) LockProblemByID(ctx context.Context, tx *sqlx.Tx, problemID uint64) (*problem.Problem, error) {
	const q = `SELECT id, title, owner_id, visibility, status, current_version_id, created_at FROM problem WHERE id = ? FOR UPDATE`
	var p problem.Problem
	if err := tx.GetContext(ctx, &p, q, problemID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, protocol.ErrNotFound
		}
		return nil, err
	}
	return &p, nil
}

func (r *Repository) CreateProblemWithDraft(ctx context.Context, tx *sqlx.Tx, p *problem.Problem, v *problem.ProblemVersion) (uint64, uint64, error) {
	res, err := tx.ExecContext(ctx, `INSERT INTO problem (title, owner_id, visibility, status) VALUES (?, ?, ?, ?)`,
		p.Title, p.OwnerID, p.Visibility, p.Status)
	if err != nil {
		return 0, 0, err
	}
	pid, err := res.LastInsertId()
	if err != nil {
		return 0, 0, err
	}
	vRes, err := tx.ExecContext(ctx, `
		INSERT INTO problem_version
			(problem_id, version_no, statement_md, difficulty, status, revision, checker_type, time_limit_ms, wall_limit_ms, memory_limit_kb, output_limit_bytes)
		VALUES (?, ?, ?, ?, ?, 0, ?, ?, ?, ?, ?)`,
		pid, v.VersionNo, v.StatementMD, v.Difficulty, v.Status, v.CheckerType, v.TimeLimitMS, v.WallLimitMS, v.MemoryLimitKB, v.OutputLimitBytes)
	if err != nil {
		return 0, 0, err
	}
	vid, err := vRes.LastInsertId()
	if err != nil {
		return 0, 0, err
	}
	return uint64(pid), uint64(vid), nil
}

func (r *Repository) FindLatestVersionByProblemID(ctx context.Context, ext sqlx.QueryerContext, problemID uint64) (*problem.ProblemVersion, error) {
	const q = `
		SELECT id, problem_id, version_no, statement_md, difficulty, status, revision, checker_type,
			time_limit_ms, wall_limit_ms, memory_limit_kb, output_limit_bytes, content_hash,
			validation_submission_id, created_at, ready_at
		FROM problem_version
		WHERE problem_id = ?
		ORDER BY version_no DESC
		LIMIT 1`
	var v problem.ProblemVersion
	if err := sqlx.GetContext(ctx, ext, &v, q, problemID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, protocol.ErrNotFound
		}
		return nil, err
	}
	return &v, nil
}

func (r *Repository) CreateDraftVersionFrom(ctx context.Context, tx *sqlx.Tx, problemID uint64, src *problem.ProblemVersion) (*problem.ProblemVersion, error) {
	var maxNo uint32
	if err := tx.GetContext(ctx, &maxNo, `SELECT COALESCE(MAX(version_no), 0) FROM problem_version WHERE problem_id = ?`, problemID); err != nil {
		return nil, err
	}
	nextNo := maxNo + 1
	res, err := tx.ExecContext(ctx, `
		INSERT INTO problem_version
			(problem_id, version_no, statement_md, difficulty, status, revision, checker_type, time_limit_ms, wall_limit_ms, memory_limit_kb, output_limit_bytes)
		VALUES (?, ?, ?, ?, 'DRAFT', 0, ?, ?, ?, ?, ?)`,
		problemID, nextNo, src.StatementMD, src.Difficulty, src.CheckerType, src.TimeLimitMS, src.WallLimitMS, src.MemoryLimitKB, src.OutputLimitBytes)
	if err != nil {
		return nil, err
	}
	vid, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	// 复制源版本的测试点元数据（复用不可变内容寻址制品对象，BR-04）
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO test_case (problem_version_id, ordinal, is_sample, input_key, expected_key, input_hash, expected_hash, input_bytes, expected_bytes)
		SELECT ?, ordinal, is_sample, input_key, expected_key, input_hash, expected_hash, input_bytes, expected_bytes
		FROM test_case WHERE problem_version_id = ? ORDER BY ordinal ASC`, vid, src.ID); err != nil {
		return nil, err
	}
	created := *src
	created.ID = uint64(vid)
	created.VersionNo = nextNo
	created.Status = protocol.VersionDraft
	created.Revision = 0
	created.ContentHash = nil
	created.ValidationSubmissionID = nil
	created.ReadyAt = nil
	return &created, nil
}

func (r *Repository) FindVersionByID(ctx context.Context, versionID uint64) (*problem.ProblemVersion, *problem.Problem, error) {
	return r.getVersion(ctx, r.db, versionID)
}

// LockVersionByID 严格按全局单表锁序先锁 problem 再锁 problem_version，消除与 PublishProblem/ForkVersion 的 AB-BA 死锁（ISSUE-005）。
func (r *Repository) LockVersionByID(ctx context.Context, tx *sqlx.Tx, versionID uint64) (*problem.ProblemVersion, *problem.Problem, error) {
	var problemID uint64
	if err := tx.GetContext(ctx, &problemID, `SELECT problem_id FROM problem_version WHERE id = ?`, versionID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, protocol.ErrNotFound
		}
		return nil, nil, err
	}
	p, err := r.LockProblemByID(ctx, tx, problemID)
	if err != nil {
		return nil, nil, err
	}
	const vq = `
		SELECT id, problem_id, version_no, statement_md, difficulty, status, revision, checker_type,
			time_limit_ms, wall_limit_ms, memory_limit_kb, output_limit_bytes, content_hash,
			validation_submission_id, created_at, ready_at
		FROM problem_version
		WHERE id = ?
		FOR UPDATE`
	var v problem.ProblemVersion
	if err := tx.GetContext(ctx, &v, vq, versionID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, protocol.ErrNotFound
		}
		return nil, nil, err
	}
	return &v, p, nil
}

func (r *Repository) getVersion(ctx context.Context, ext sqlx.QueryerContext, versionID uint64) (*problem.ProblemVersion, *problem.Problem, error) {
	const q = `
		SELECT
			v.id AS v_id, v.problem_id AS v_problem_id, v.version_no AS v_version_no, v.statement_md AS v_statement_md,
			v.difficulty AS v_difficulty, v.status AS v_status, v.revision AS v_revision, v.checker_type AS v_checker_type,
			v.time_limit_ms AS v_time_limit_ms, v.wall_limit_ms AS v_wall_limit_ms, v.memory_limit_kb AS v_memory_limit_kb,
			v.output_limit_bytes AS v_output_limit_bytes, v.content_hash AS v_content_hash,
			v.validation_submission_id AS v_validation_submission_id, v.created_at AS v_created_at, v.ready_at AS v_ready_at,
			p.id AS p_id, p.title AS p_title, p.owner_id AS p_owner_id, p.visibility AS p_visibility,
			p.status AS p_status, p.current_version_id AS p_current_version_id, p.created_at AS p_created_at
		FROM problem_version v
		JOIN problem p ON p.id = v.problem_id
		WHERE v.id = ?`
	var row struct {
		VID                     uint64                     `db:"v_id"`
		VProblemID              uint64                     `db:"v_problem_id"`
		VVersionNo              uint32                     `db:"v_version_no"`
		VStatementMD            string                     `db:"v_statement_md"`
		VDifficulty             protocol.Difficulty        `db:"v_difficulty"`
		VStatus                 protocol.VersionStatus     `db:"v_status"`
		VRevision               uint32                     `db:"v_revision"`
		VCheckerType            protocol.CheckerType       `db:"v_checker_type"`
		VTimeLimitMS            uint32                     `db:"v_time_limit_ms"`
		VWallLimitMS            uint32                     `db:"v_wall_limit_ms"`
		VMemoryLimitKB          uint32                     `db:"v_memory_limit_kb"`
		VOutputLimitBytes       uint32                     `db:"v_output_limit_bytes"`
		VContentHash            *string                    `db:"v_content_hash"`
		VValidationSubmissionID *uint64                    `db:"v_validation_submission_id"`
		VCreatedAt              time.Time                  `db:"v_created_at"`
		VReadyAt                *time.Time                 `db:"v_ready_at"`
		PID                     uint64                     `db:"p_id"`
		PTitle                  string                     `db:"p_title"`
		POwnerID                uint64                     `db:"p_owner_id"`
		PVisibility             protocol.ProblemVisibility `db:"p_visibility"`
		PStatus                 protocol.ProblemStatus     `db:"p_status"`
		PCurrentVersionID       *uint64                    `db:"p_current_version_id"`
		PCreatedAt              time.Time                  `db:"p_created_at"`
	}
	if err := sqlx.GetContext(ctx, ext, &row, q, versionID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, protocol.ErrNotFound
		}
		return nil, nil, err
	}
	v := &problem.ProblemVersion{
		ID:                     row.VID,
		ProblemID:              row.VProblemID,
		VersionNo:              row.VVersionNo,
		StatementMD:            row.VStatementMD,
		Difficulty:             row.VDifficulty,
		Status:                 row.VStatus,
		Revision:               row.VRevision,
		CheckerType:            row.VCheckerType,
		TimeLimitMS:            row.VTimeLimitMS,
		WallLimitMS:            row.VWallLimitMS,
		MemoryLimitKB:          row.VMemoryLimitKB,
		OutputLimitBytes:       row.VOutputLimitBytes,
		ContentHash:            row.VContentHash,
		ValidationSubmissionID: row.VValidationSubmissionID,
		CreatedAt:              row.VCreatedAt,
		ReadyAt:                row.VReadyAt,
	}
	p := &problem.Problem{
		ID:               row.PID,
		Title:            row.PTitle,
		OwnerID:          row.POwnerID,
		Visibility:       row.PVisibility,
		Status:           row.PStatus,
		CurrentVersionID: row.PCurrentVersionID,
		CreatedAt:        row.PCreatedAt,
	}
	return v, p, nil
}

func (r *Repository) UpdateDraftVersion(ctx context.Context, tx *sqlx.Tx, v *problem.ProblemVersion, expectedRevision uint32) error {
	const q = `
		UPDATE problem_version
		SET statement_md = ?, difficulty = ?, checker_type = ?, time_limit_ms = ?, wall_limit_ms = ?, memory_limit_kb = ?, output_limit_bytes = ?, revision = revision + 1
		WHERE id = ? AND status = 'DRAFT' AND revision = ?`
	res, err := tx.ExecContext(ctx, q, v.StatementMD, v.Difficulty, v.CheckerType, v.TimeLimitMS, v.WallLimitMS, v.MemoryLimitKB, v.OutputLimitBytes, v.ID, expectedRevision)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w: stale version revision", protocol.ErrConflict)
	}
	return nil
}

func (r *Repository) MarkVersionValidating(ctx context.Context, tx *sqlx.Tx, versionID uint64, contentHash string, validationSubID uint64) error {
	const q = `UPDATE problem_version SET status = 'VALIDATING', content_hash = ?, validation_submission_id = ? WHERE id = ? AND status = 'DRAFT'`
	res, err := tx.ExecContext(ctx, q, contentHash, validationSubID, versionID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return protocol.ErrConflict
	}
	return nil
}

func (r *Repository) MarkVersionReady(ctx context.Context, tx *sqlx.Tx, versionID uint64, expectedContentHash string, readyAt time.Time) (bool, error) {
	const q = `UPDATE problem_version SET status = 'READY', ready_at = ? WHERE id = ? AND status = 'VALIDATING' AND content_hash = ?`
	res, err := tx.ExecContext(ctx, q, readyAt, versionID, expectedContentHash)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (r *Repository) RevertVersionToDraft(ctx context.Context, tx *sqlx.Tx, versionID uint64) error {
	_, err := tx.ExecContext(ctx, `UPDATE problem_version SET status = 'DRAFT' WHERE id = ? AND status = 'VALIDATING'`, versionID)
	return err
}

func (r *Repository) SetCurrentVersion(ctx context.Context, tx *sqlx.Tx, problemID, versionID uint64, visibility protocol.ProblemVisibility) error {
	_, err := tx.ExecContext(ctx, `UPDATE problem SET current_version_id = ?, visibility = ? WHERE id = ?`, versionID, visibility, problemID)
	return err
}

func (r *Repository) FindTestCaseByOrdinal(ctx context.Context, ext sqlx.QueryerContext, versionID uint64, ordinal uint16) (*problem.TestCase, error) {
	const q = `SELECT id, problem_version_id, ordinal, is_sample, input_key, expected_key, input_hash, expected_hash, input_bytes, expected_bytes
		FROM test_case WHERE problem_version_id = ? AND ordinal = ? LIMIT 1`
	var tc problem.TestCase
	if err := sqlx.GetContext(ctx, ext, &tc, q, versionID, ordinal); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, protocol.ErrNotFound
		}
		return nil, err
	}
	return &tc, nil
}

func (r *Repository) UpsertTestCase(ctx context.Context, tx *sqlx.Tx, tc *problem.TestCase) (uint64, error) {
	const q = `
		INSERT INTO test_case (problem_version_id, ordinal, is_sample, input_key, expected_key, input_hash, expected_hash, input_bytes, expected_bytes)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON DUPLICATE KEY UPDATE
			id = LAST_INSERT_ID(id),
			is_sample = VALUES(is_sample),
			input_key = VALUES(input_key),
			expected_key = VALUES(expected_key),
			input_hash = VALUES(input_hash),
			expected_hash = VALUES(expected_hash),
			input_bytes = VALUES(input_bytes),
			expected_bytes = VALUES(expected_bytes)`
	res, err := tx.ExecContext(ctx, q, tc.ProblemVersionID, tc.Ordinal, tc.IsSample, tc.InputKey, tc.ExpectedKey, tc.InputHash, tc.ExpectedHash, tc.InputBytes, tc.ExpectedBytes)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil || id == 0 {
		existing, findErr := r.FindTestCaseByOrdinal(ctx, tx, tc.ProblemVersionID, tc.Ordinal)
		if findErr == nil {
			return existing.ID, nil
		}
		return 0, err
	}
	return uint64(id), nil
}

func (r *Repository) ListTestCasesByVersion(ctx context.Context, ext sqlx.QueryerContext, versionID uint64) ([]problem.TestCase, error) {
	const q = `SELECT id, problem_version_id, ordinal, is_sample, input_key, expected_key, input_hash, expected_hash, input_bytes, expected_bytes
		FROM test_case WHERE problem_version_id = ? ORDER BY ordinal ASC`
	var cases []problem.TestCase
	if err := sqlx.SelectContext(ctx, ext, &cases, q, versionID); err != nil {
		return nil, err
	}
	return cases, nil
}
