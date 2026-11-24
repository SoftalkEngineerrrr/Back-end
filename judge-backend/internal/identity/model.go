package identity

import (
	"strings"
	"time"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// User 对应领域模型 User 与数据表 app_user（§3.6、§5.3.1）。
type User struct {
	ID           uint64              `db:"id"`
	Username     string              `db:"username"`
	DisplayName  string              `db:"display_name"`
	PasswordHash string              `db:"password_hash"`
	Role         protocol.UserRole   `db:"role"`
	Status       protocol.UserStatus `db:"status"`
	LastSubmitAt *time.Time          `db:"last_submit_at"`
	CreatedAt    time.Time           `db:"created_at"`
	UpdatedAt    time.Time           `db:"updated_at"`
}

// Session 对应领域模型 Session 与数据表 web_session（§4.7、§5.3.2）。
type Session struct {
	ID        uint64     `db:"id"`
	TokenHash string     `db:"token_hash"`
	UserID    uint64     `db:"user_id"`
	ExpiresAt time.Time  `db:"expires_at"`
	RevokedAt *time.Time `db:"revoked_at"`
	CreatedAt time.Time  `db:"created_at"`
}

// AuthPrincipal 表示经服务端会话鉴权后的当前请求主体（§4.2 Go 应用边界）。
type AuthPrincipal struct {
	UserID      uint64
	Username    string
	DisplayName string
	Role        protocol.UserRole
	SessionID   uint64
	TokenHash   string
}

// NormalizeUsername 对登录名做归一化处理以保证唯一性（§5.1、§5.3.1）。
func NormalizeUsername(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

// IsActive 判断用户账户及会话是否有效（对应 UC-01、UC-10）。
func (u *User) IsActive() bool {
	return u.Status == protocol.UserStatusActive
}

// IsValid 判断会话在给定数据库 UTC 时间下是否未撤销且未过期（对应 §5.3.2）。
func (s *Session) IsValid(dbNow time.Time) bool {
	return s.RevokedAt == nil && s.ExpiresAt.After(dbNow)
}
