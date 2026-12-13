package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
	"github.com/jmoiron/sqlx"
)

// Config 定义 MySQL 连接配置（对应 §4.2、§5.1、§9.1）。
type Config struct {
	DSN             string
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
}

// NormalizeDSN 强制在 DSN 层面启用 READ-COMMITTED、clientFoundRows、parseTime 与 UTC 时区，
// 确保连接池内所有新建物理连接一致生效（修复单连接 SET SESSION 与 RowsAffected==0 误报，ISSUE-014）。
func NormalizeDSN(rawDSN string) (string, error) {
	parsed, err := gomysql.ParseDSN(rawDSN)
	if err != nil {
		return "", fmt.Errorf("parse mysql dsn: %w", err)
	}
	parsed.ParseTime = true
	parsed.Loc = time.UTC
	parsed.ClientFoundRows = true
	if parsed.Params == nil {
		parsed.Params = make(map[string]string)
	}
	parsed.Params["transaction_isolation"] = "'READ-COMMITTED'"
	return parsed.FormatDSN(), nil
}

// NewDB 创建配置了 UTC 时区、clientFoundRows 与全池 READ COMMITTED 隔离级别的 MySQL 连接池（对应 §4.2、§5.1、ISSUE-014）。
func NewDB(ctx context.Context, cfg Config) (*sqlx.DB, error) {
	dsn, err := NormalizeDSN(cfg.DSN)
	if err != nil {
		return nil, err
	}
	db, err := sqlx.ConnectContext(ctx, "mysql", dsn)
	if err != nil {
		return nil, fmt.Errorf("connect mysql: %w", err)
	}
	if cfg.MaxOpenConns > 0 {
		db.SetMaxOpenConns(cfg.MaxOpenConns)
	}
	if cfg.MaxIdleConns > 0 {
		db.SetMaxIdleConns(cfg.MaxIdleConns)
	}
	if cfg.ConnMaxLifetime > 0 {
		db.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	}
	return db, nil
}

// WithTx 在显式数据库事务中执行 fn，使用 defer Rollback 并在无错误时 Commit（对应 §4.2 Go 显式事务）。
func WithTx(ctx context.Context, db *sqlx.DB, fn func(tx *sqlx.Tx) error) (err error) {
	tx, err := db.BeginTxx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() {
		if p := recover(); p != nil {
			// panic 回滚属收尾动作，继续向上传播原始 panic。
			_ = tx.Rollback()
			panic(p)
		}
		if err != nil {
			// 业务错误回滚属收尾动作，保留原始业务错误返回给调用方。
			_ = tx.Rollback()
		}
	}()

	if err = fn(tx); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit tx: %w", err)
	}
	return nil
}

// NowUTC 从数据库读取当前 UTC 时间（DATETIME(3) 精度），禁止使用客户端或应用本地时钟（对应 BR-01、§4.2）。
func NowUTC(ctx context.Context, ext sqlx.QueryerContext) (time.Time, error) {
	var now time.Time
	if err := sqlx.GetContext(ctx, ext, &now, "SELECT UTC_TIMESTAMP(3)"); err != nil {
		return time.Time{}, fmt.Errorf("query db utc time: %w", err)
	}
	return now.UTC(), nil
}
