package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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

func (r *Repository) ListPublic(ctx context.Context, filter problem.ProblemFilter) ([]problem.Problem, int64, error) {
	const countQ = `SELECT COUNT(*) FROM problem WHERE visibility = 'PUBLIC' AND status = 'ACTIVE' AND current_version_id IS NOT NULL`
	var total int64
	if err := r.db.GetContext(ctx, &total, countQ); err != nil {
		return nil, 0, err
	}
	offset := (filter.Page - 1) * filter.Size
	const listQ = `SELECT id, title, owner_id, visibility, status, current_version_id, created_at
		FROM problem
		WHERE visibility = 'PUBLIC' AND status = 'ACTIVE' AND current_version_id IS NOT NULL
		ORDER BY id DESC LIMIT ? OFFSET ?`
	var items []problem.Problem
	if err := r.db.SelectContext(ctx, &items, listQ, filter.Size, offset); err != nil {
		return nil, 0, err
	}
	return items, total, nil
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
	return r.getVersion(ctx, r.db, versionID, false)
}

func (r *Repository) LockVersionByID(ctx context.Context, tx *sqlx.Tx, versionID uint64) (*problem.ProblemVersion, *problem.Problem, error) {
	return r.getVersion(ctx, tx, versionID, true)
}

func (r *Repository) getVersion(ctx context.Context, ext sqlx.QueryerContext, versionID uint64, forUpdate bool) (*problem.ProblemVersion, *problem.Problem, error) {
	suffix := ""
	if forUpdate {
		suffix = " FOR UPDATE"
	}
	q := fmt.Sprintf(`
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
		WHERE v.id = ?%s`, suffix)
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

func (r *Repository) UpsertTestCase(ctx context.Context, tx *sqlx.Tx, tc *problem.TestCase) (uint64, error) {
	const q = `
		INSERT INTO test_case (problem_version_id, ordinal, is_sample, input_key, expected_key, input_hash, expected_hash, input_bytes, expected_bytes)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON DUPLICATE KEY UPDATE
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
	if err != nil {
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
