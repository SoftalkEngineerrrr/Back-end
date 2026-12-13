package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jmoiron/sqlx"

	"github.com/SoftalkEngineerrrr/Back-end/internal/identity"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// Repository 实现 identity.UserRepository 与 identity.SessionRepository（对应 §5.3.1-5.3.2、§7.5）。
type Repository struct {
	db *sqlx.DB
}

// NewRepository 创建 identity MySQL 仓储。
func NewRepository(db *sqlx.DB) *Repository {
	return &Repository{db: db}
}

func (r *Repository) FindByUsername(ctx context.Context, username string) (*identity.User, error) {
	const q = `SELECT id, username, display_name, password_hash, role, status, last_submit_at, created_at, updated_at
		FROM app_user WHERE username = ? LIMIT 1`
	var u identity.User
	if err := r.db.GetContext(ctx, &u, q, username); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, protocol.ErrNotFound
		}
		return nil, err
	}
	return &u, nil
}

func (r *Repository) FindByID(ctx context.Context, id uint64) (*identity.User, error) {
	const q = `SELECT id, username, display_name, password_hash, role, status, last_submit_at, created_at, updated_at
		FROM app_user WHERE id = ? LIMIT 1`
	var u identity.User
	if err := r.db.GetContext(ctx, &u, q, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, protocol.ErrNotFound
		}
		return nil, err
	}
	return &u, nil
}

func (r *Repository) ListUsers(ctx context.Context, role *protocol.UserRole, activeOnly bool, page, size int) ([]identity.User, int64, error) {
	where := "WHERE 1=1"
	args := make([]any, 0, 4)
	if role != nil {
		where += " AND role = ?"
		args = append(args, *role)
	}
	if activeOnly {
		where += " AND status = 'ACTIVE'"
	}
	var total int64
	if err := r.db.GetContext(ctx, &total, "SELECT COUNT(*) FROM app_user "+where, args...); err != nil {
		return nil, 0, err
	}
	offset := (page - 1) * size
	listArgs := append(append([]any{}, args...), size, offset)
	q := `SELECT id, username, display_name, password_hash, role, status, last_submit_at, created_at, updated_at
		FROM app_user ` + where + ` ORDER BY id ASC LIMIT ? OFFSET ?`
	var users []identity.User
	if err := r.db.SelectContext(ctx, &users, q, listArgs...); err != nil {
		return nil, 0, err
	}
	return users, total, nil
}

func (r *Repository) Create(ctx context.Context, ext sqlx.ExecerContext, u *identity.User) (uint64, error) {
	const q = `INSERT INTO app_user (username, display_name, password_hash, role, status)
		VALUES (?, ?, ?, ?, ?)`
	res, err := ext.ExecContext(ctx, q, u.Username, u.DisplayName, u.PasswordHash, u.Role, u.Status)
	if err != nil {
		var mysqlErr *mysql.MySQLError
		if errors.As(err, &mysqlErr) && mysqlErr.Number == 1062 {
			return 0, fmt.Errorf("%w: username already exists", protocol.ErrConflict)
		}
		return 0, fmt.Errorf("insert app_user: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	return uint64(id), nil
}

func (r *Repository) UpdateStatus(ctx context.Context, ext sqlx.ExecerContext, userID uint64, status protocol.UserStatus) error {
	const q = `UPDATE app_user SET status = ?, updated_at = UTC_TIMESTAMP(3) WHERE id = ?`
	res, err := ext.ExecContext(ctx, q, status, userID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return protocol.ErrNotFound
	}
	return nil
}

// CreateSession 写入 web_session 记录。
func (r *Repository) CreateSession(ctx context.Context, ext sqlx.ExecerContext, s *identity.Session) (uint64, error) {
	const q = `INSERT INTO web_session (token_hash, user_id, expires_at) VALUES (?, ?, ?)`
	res, err := ext.ExecContext(ctx, q, s.TokenHash, s.UserID, s.ExpiresAt)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	return uint64(id), nil
}

// SessionRepoAdapter 将 SessionRepository 显式适配到 Repository 方法（避免与 UserRepository 方法签名冲突）。
type SessionRepoAdapter struct {
	*Repository
}

func NewSessionRepoAdapter(r *Repository) *SessionRepoAdapter {
	return &SessionRepoAdapter{Repository: r}
}

func (a *SessionRepoAdapter) Create(ctx context.Context, ext sqlx.ExecerContext, s *identity.Session) (uint64, error) {
	return a.Repository.CreateSession(ctx, ext, s)
}

func (a *SessionRepoAdapter) FindValidByTokenHash(ctx context.Context, tokenHash string, dbNow time.Time) (*identity.Session, *identity.User, error) {
	const q = `
		SELECT
			s.id AS s_id, s.token_hash AS s_token_hash, s.user_id AS s_user_id, s.expires_at AS s_expires_at,
			s.revoked_at AS s_revoked_at, s.created_at AS s_created_at,
			u.id AS u_id, u.username AS u_username, u.display_name AS u_display_name, u.password_hash AS u_password_hash,
			u.role AS u_role, u.status AS u_status, u.last_submit_at AS u_last_submit_at, u.created_at AS u_created_at, u.updated_at AS u_updated_at
		FROM web_session s
		JOIN app_user u ON u.id = s.user_id
		WHERE s.token_hash = ? AND s.revoked_at IS NULL AND s.expires_at > ?
		LIMIT 1`
	var row struct {
		SID           uint64              `db:"s_id"`
		STokenHash    string              `db:"s_token_hash"`
		SUserID       uint64              `db:"s_user_id"`
		SExpiresAt    time.Time           `db:"s_expires_at"`
		SRevokedAt    *time.Time          `db:"s_revoked_at"`
		SCreatedAt    time.Time           `db:"s_created_at"`
		UID           uint64              `db:"u_id"`
		UUsername     string              `db:"u_username"`
		UDisplayName  string              `db:"u_display_name"`
		UPasswordHash string              `db:"u_password_hash"`
		URole         protocol.UserRole   `db:"u_role"`
		UStatus       protocol.UserStatus `db:"u_status"`
		ULastSubmitAt *time.Time          `db:"u_last_submit_at"`
		UCreatedAt    time.Time           `db:"u_created_at"`
		UUpdatedAt    time.Time           `db:"u_updated_at"`
	}
	if err := a.db.GetContext(ctx, &row, q, tokenHash, dbNow); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, protocol.ErrNotFound
		}
		return nil, nil, err
	}
	sess := &identity.Session{
		ID:        row.SID,
		TokenHash: row.STokenHash,
		UserID:    row.SUserID,
		ExpiresAt: row.SExpiresAt,
		RevokedAt: row.SRevokedAt,
		CreatedAt: row.SCreatedAt,
	}
	u := &identity.User{
		ID:           row.UID,
		Username:     row.UUsername,
		DisplayName:  row.UDisplayName,
		PasswordHash: row.UPasswordHash,
		Role:         row.URole,
		Status:       row.UStatus,
		LastSubmitAt: row.ULastSubmitAt,
		CreatedAt:    row.UCreatedAt,
		UpdatedAt:    row.UUpdatedAt,
	}
	return sess, u, nil
}

func (a *SessionRepoAdapter) RevokeByTokenHash(ctx context.Context, tokenHash string, dbNow time.Time) error {
	const q = `UPDATE web_session SET revoked_at = ? WHERE token_hash = ? AND revoked_at IS NULL`
	_, err := a.db.ExecContext(ctx, q, dbNow, tokenHash)
	return err
}

func (a *SessionRepoAdapter) RevokeAllByUserID(ctx context.Context, ext sqlx.ExecerContext, userID uint64, dbNow time.Time) error {
	const q = `UPDATE web_session SET revoked_at = ? WHERE user_id = ? AND revoked_at IS NULL`
	_, err := ext.ExecContext(ctx, q, dbNow, userID)
	return err
}
