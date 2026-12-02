package identity

import (
	"context"
	"time"

	"github.com/jmoiron/sqlx"
	"golang.org/x/crypto/bcrypt"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// UserRepository 定义用户持久化窄接口（对应 §4.7、§5.3.1）。
type UserRepository interface {
	FindByUsername(ctx context.Context, username string) (*User, error)
	FindByID(ctx context.Context, id uint64) (*User, error)
	ListUsers(ctx context.Context, role *protocol.UserRole, activeOnly bool, page, size int) ([]User, int64, error)
	Create(ctx context.Context, ext sqlx.ExecerContext, u *User) (uint64, error)
	UpdateStatus(ctx context.Context, ext sqlx.ExecerContext, userID uint64, status protocol.UserStatus) error
}

// SessionRepository 定义服务端会话持久化窄接口（对应 §4.7、§5.3.2）。
type SessionRepository interface {
	Create(ctx context.Context, ext sqlx.ExecerContext, s *Session) (uint64, error)
	FindValidByTokenHash(ctx context.Context, tokenHash string, dbNow time.Time) (*Session, *User, error)
	RevokeByTokenHash(ctx context.Context, tokenHash string, dbNow time.Time) error
	RevokeAllByUserID(ctx context.Context, ext sqlx.ExecerContext, userID uint64, dbNow time.Time) error
}

// PasswordEncoder 定义密码哈希与校验接口（对应 §4.2、§4.7）。
type PasswordEncoder interface {
	Hash(password string) (string, error)
	Verify(hash, password string) error
}

// BcryptEncoder 使用 golang.org/x/crypto/bcrypt 实现密码编码（对应 §4.2）。
type BcryptEncoder struct {
	cost int
}

// NewBcryptEncoder 创建 Bcrypt 密码编码器。
func NewBcryptEncoder(cost int) *BcryptEncoder {
	if cost < bcrypt.MinCost {
		cost = bcrypt.DefaultCost
	}
	return &BcryptEncoder{cost: cost}
}

func (e *BcryptEncoder) Hash(password string) (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(password), e.cost)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (e *BcryptEncoder) Verify(hash, password string) error {
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password))
}
