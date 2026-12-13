package identity

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"

	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/logging"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/mysql"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// dummyBcryptHash 用于用户不存在或已停用时执行占位比对，抹平登录耗时侧信道（ISSUE-017）。
const dummyBcryptHash = "$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"

// IdentityService 协调登录、会话校验、注销与管理员账户生命周期（对应 UC-01、UC-10、R06、S06）。
type IdentityService struct {
	db         *sqlx.DB
	users      UserRepository
	sessions   SessionRepository
	encoder    PasswordEncoder
	audit      logging.AuditRepository
	csrfSecret []byte
	sessionTTL time.Duration
}

// NewIdentityService 通过显式构造函数注入依赖（对应 ADR-09）。
func NewIdentityService(
	db *sqlx.DB,
	users UserRepository,
	sessions SessionRepository,
	encoder PasswordEncoder,
	audit logging.AuditRepository,
	csrfSecret []byte,
	sessionTTL time.Duration,
) *IdentityService {
	if sessionTTL <= 0 {
		sessionTTL = 8 * time.Hour // 默认会话 8 小时（§5.3.2）
	}
	return &IdentityService{
		db:         db,
		users:      users,
		sessions:   sessions,
		encoder:    encoder,
		audit:      audit,
		csrfSecret: csrfSecret,
		sessionTTL: sessionTTL,
	}
}

// LoginResult 返回会话原始令牌（仅用于写入 HttpOnly Cookie）、CSRF 令牌、服务端 UTC 时间与用户概要。
type LoginResult struct {
	RawToken   string
	CSRFToken  string
	User       *User
	ServerTime time.Time
	ExpiresAt  time.Time
}

// Login 验证账户密码并签发服务端随机令牌会话（对应 UC-01、§4.2、§5.3.2、ISSUE-017）。
func (s *IdentityService) Login(ctx context.Context, username, password string) (*LoginResult, error) {
	norm := NormalizeUsername(username)
	u, err := s.users.FindByUsername(ctx, norm)
	if err != nil {
		if errors.Is(err, protocol.ErrNotFound) {
			// 执行恒定时间占位 bcrypt 比对，避免通过响应耗时枚举有效用户名（ISSUE-017）。
			_ = s.encoder.Verify(dummyBcryptHash, password)
			return nil, fmt.Errorf("%w: invalid credentials", protocol.ErrUnauthorized)
		}
		return nil, fmt.Errorf("find user by username: %w", err)
	}
	if !u.IsActive() {
		_ = s.encoder.Verify(u.PasswordHash, password)
		return nil, fmt.Errorf("%w: invalid credentials", protocol.ErrUnauthorized)
	}
	if err := s.encoder.Verify(u.PasswordHash, password); err != nil {
		return nil, fmt.Errorf("%w: invalid credentials", protocol.ErrUnauthorized)
	}

	rawBytes := make([]byte, 32)
	if _, err := rand.Read(rawBytes); err != nil {
		return nil, fmt.Errorf("generate session token: %w", err)
	}
	rawToken := hex.EncodeToString(rawBytes)
	tokenHash := HashSessionToken(rawToken)

	dbNow, err := s.ServerNow(ctx)
	if err != nil {
		return nil, err
	}
	expiresAt := dbNow.Add(s.sessionTTL)
	sess := &Session{
		TokenHash: tokenHash,
		UserID:    u.ID,
		ExpiresAt: expiresAt,
	}
	if _, err := s.sessions.Create(ctx, s.db, sess); err != nil {
		return nil, fmt.Errorf("persist session: %w", err)
	}

	return &LoginResult{
		RawToken:   rawToken,
		CSRFToken:  s.DeriveCSRFToken(tokenHash),
		User:       u,
		ServerTime: dbNow.UTC(),
		ExpiresAt:  expiresAt,
	}, nil
}

// ServerNow 返回数据库基准 UTC 时间，供前端倒计时校准（对应 BR-01、§6.3）。
func (s *IdentityService) ServerNow(ctx context.Context) (time.Time, error) {
	if s.db == nil {
		return time.Now().UTC(), nil
	}
	return mysql.NowUTC(ctx, s.db)
}

// GetUserByID 按 ID 查询用户概要。
func (s *IdentityService) GetUserByID(ctx context.Context, id uint64) (*User, error) {
	return s.users.FindByID(ctx, id)
}

// ListUsers 分页查询系统账户列表（对应 §6.1 GET /admin/users）。
func (s *IdentityService) ListUsers(ctx context.Context, page, size int) ([]User, int64, error) {
	return s.users.ListUsers(ctx, nil, false, page, size)
}

// ListActiveStudents 查询所有启用状态的学生账户（移除 100 人硬截断上限，ISSUE-029）。
func (s *IdentityService) ListActiveStudents(ctx context.Context) ([]User, error) {
	role := protocol.RoleStudent
	const pageSize = 500
	var all []User
	for page := 1; page <= 20; page++ {
		batch, total, err := s.users.ListUsers(ctx, &role, true, page, pageSize)
		if err != nil {
			return nil, err
		}
		all = append(all, batch...)
		if int64(len(all)) >= total || len(batch) < pageSize {
			break
		}
	}
	return all, nil
}

// Logout 撤销当前会话（对应 UC-01、§6.1 POST /auth/logout）。
func (s *IdentityService) Logout(ctx context.Context, rawToken string) error {
	dbNow, err := s.ServerNow(ctx)
	if err != nil {
		return err
	}
	return s.sessions.RevokeByTokenHash(ctx, HashSessionToken(rawToken), dbNow)
}

// Authenticate 根据 Cookie 中的原始会话令牌校验当前会话与账户有效性（对应 §4.2）。
func (s *IdentityService) Authenticate(ctx context.Context, rawToken string) (*AuthPrincipal, error) {
	if rawToken == "" {
		return nil, protocol.ErrUnauthorized
	}
	dbNow, err := s.ServerNow(ctx)
	if err != nil {
		return nil, err
	}
	tokenHash := HashSessionToken(rawToken)
	sess, u, err := s.sessions.FindValidByTokenHash(ctx, tokenHash, dbNow)
	if err != nil {
		if errors.Is(err, protocol.ErrNotFound) {
			return nil, protocol.ErrUnauthorized
		}
		return nil, fmt.Errorf("find valid session: %w", err)
	}
	if !sess.IsValid(dbNow) || !u.IsActive() {
		return nil, protocol.ErrUnauthorized
	}
	return &AuthPrincipal{
		UserID:      u.ID,
		Username:    u.Username,
		DisplayName: u.DisplayName,
		Role:        u.Role,
		SessionID:   sess.ID,
		TokenHash:   tokenHash,
	}, nil
}

// CreateUser 由管理员创建新账户并写入审计日志（对应 UC-10、§6.1 POST /admin/users、ISSUE-017）。
func (s *IdentityService) CreateUser(ctx context.Context, actor *AuthPrincipal, username, displayName, initialPassword string, role protocol.UserRole) (*User, error) {
	norm := NormalizeUsername(username)
	trimmedDisplay := strings.TrimSpace(displayName)
	displayRunes := utf8.RuneCountInString(trimmedDisplay)
	if len(norm) < 3 || len(norm) > 64 || displayRunes < 1 || displayRunes > 64 || len(initialPassword) < 8 || len(initialPassword) > 72 {
		return nil, fmt.Errorf("%w: invalid user fields (password must be 8..72 bytes)", protocol.ErrValidation)
	}
	if !protocol.IsValidUserRole(role) {
		return nil, fmt.Errorf("%w: invalid user role", protocol.ErrValidation)
	}
	hash, err := s.encoder.Hash(initialPassword)
	if err != nil {
		return nil, fmt.Errorf("hash password: %w", err)
	}

	u := &User{
		Username:     norm,
		DisplayName:  trimmedDisplay,
		PasswordHash: hash,
		Role:         role,
		Status:       protocol.UserStatusActive,
	}

	err = mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		id, err := s.users.Create(ctx, tx, u)
		if err != nil {
			return err
		}
		u.ID = id
		return s.audit.Record(ctx, tx, logging.AuditEntry{
			ActorUserID: &actor.UserID,
			Action:      "USER_CREATED",
			TargetType:  "app_user",
			TargetID:    id,
			Detail:      map[string]any{"username": norm, "role": role},
			RequestID:   logging.RequestIDFromContext(ctx),
		})
	})
	if err != nil {
		return nil, err
	}
	return u, nil
}

// UpdateUserStatus 启用或停用账户；禁止管理员停用自身，停用时同事务撤销该用户所有有效会话并审计（对应 S06、ISSUE-017）。
func (s *IdentityService) UpdateUserStatus(ctx context.Context, actor *AuthPrincipal, targetUserID uint64, status protocol.UserStatus) error {
	if status != protocol.UserStatusActive && status != protocol.UserStatusDisabled {
		return fmt.Errorf("%w: invalid user status", protocol.ErrValidation)
	}
	if actor != nil && actor.UserID == targetUserID && status == protocol.UserStatusDisabled {
		return fmt.Errorf("%w: administrator cannot disable own account", protocol.ErrConflict)
	}
	return mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		dbNow, err := mysql.NowUTC(ctx, tx)
		if err != nil {
			return err
		}
		if err := s.users.UpdateStatus(ctx, tx, targetUserID, status); err != nil {
			return err
		}
		if status == protocol.UserStatusDisabled {
			if err := s.sessions.RevokeAllByUserID(ctx, tx, targetUserID, dbNow); err != nil {
				return err
			}
		}
		return s.audit.Record(ctx, tx, logging.AuditEntry{
			ActorUserID: &actor.UserID,
			Action:      "USER_STATUS_UPDATED",
			TargetType:  "app_user",
			TargetID:    targetUserID,
			Detail:      map[string]any{"status": status},
			RequestID:   logging.RequestIDFromContext(ctx),
		})
	})
}

// DeriveCSRFToken 从服务端密钥与会话令牌哈希派生 CSRF Token，无需额外持久化（对应 §5.3.2）。
func (s *IdentityService) DeriveCSRFToken(tokenHash string) string {
	mac := hmac.New(sha256.New, s.csrfSecret)
	mac.Write([]byte(tokenHash))
	return hex.EncodeToString(mac.Sum(nil))
}

// VerifyCSRFToken 校验请求头携带的 CSRF Token 与当前会话是否匹配。
func (s *IdentityService) VerifyCSRFToken(tokenHash, provided string) bool {
	expected := s.DeriveCSRFToken(tokenHash)
	return hmac.Equal([]byte(expected), []byte(provided))
}

// HashSessionToken 使用 SHA-256 生成 64 位小写十六进制会话摘要（对应 §5.3.2）。
func HashSessionToken(rawToken string) string {
	sum := sha256.Sum256([]byte(rawToken))
	return hex.EncodeToString(sum[:])
}
