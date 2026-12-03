package logging

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
)

type ctxKey string

const (
	requestIDKey    ctxKey = "requestId"
	submissionIDKey ctxKey = "submissionId"
	attemptIDKey    ctxKey = "attemptId"
)

// ParseLevel 将环境变量 LOG_LEVEL 字符串解析为 slog.Level（默认 INFO）。
func ParseLevel(raw string) slog.Level {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "DEBUG":
		return slog.LevelDebug
	case "WARN", "WARNING":
		return slog.LevelWarn
	case "ERROR":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// NewLogger 创建结构化 JSON slog 日志器（对应 §4.2、§9.2）。
// 日志严禁记录密码、令牌、完整源码或隐藏测试答案。
func NewLogger(w io.Writer, level slog.Level) *slog.Logger {
	if w == nil {
		w = os.Stdout
	}
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{
		Level: level,
	}))
}

// WithRequestID 将 requestId 注入 context 以便日志串联（对应 NFR-09、§9.2）。
func WithRequestID(ctx context.Context, requestID string) context.Context {
	return context.WithValue(ctx, requestIDKey, requestID)
}

// RequestIDFromContext 从 context 提取 requestId。
func RequestIDFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(requestIDKey).(string); ok {
		return v
	}
	return ""
}

// WithTraceIDs 将 submissionId 与 attemptId 注入 context 以便关联多次执行历史（对应 NFR-09）。
func WithTraceIDs(ctx context.Context, submissionID, attemptID string) context.Context {
	ctx = context.WithValue(ctx, submissionIDKey, submissionID)
	return context.WithValue(ctx, attemptIDKey, attemptID)
}

// FromContext 返回附带 requestId、submissionId、attemptId 的日志器。
func FromContext(ctx context.Context, base *slog.Logger) *slog.Logger {
	l := base
	if reqID, ok := ctx.Value(requestIDKey).(string); ok && reqID != "" {
		l = l.With("requestId", reqID)
	}
	if subID, ok := ctx.Value(submissionIDKey).(string); ok && subID != "" {
		l = l.With("submissionId", subID)
	}
	if attID, ok := ctx.Value(attemptIDKey).(string); ok && attID != "" {
		l = l.With("attemptId", attID)
	}
	return l
}

// AuditEntry 表示一条敏感操作审计记录（对应 §5.3.15 audit_log）。
type AuditEntry struct {
	ActorUserID  *uint64
	ActorService *string
	Action       string
	TargetType   string
	TargetID     uint64
	Detail       map[string]any
	RequestID    string
}

// AuditRepository 定义审计日志持久化窄接口（只允许新增，不提供删除/更新，对应 §5.3.15）。
type AuditRepository interface {
	Record(ctx context.Context, ext sqlx.ExecerContext, entry AuditEntry) error
}

// MySQLAuditRepository 实现 audit_log 的只增持久化。
type MySQLAuditRepository struct{}

// NewMySQLAuditRepository 创建审计仓储实例。
func NewMySQLAuditRepository() *MySQLAuditRepository {
	return &MySQLAuditRepository{}
}

// Record 将敏感操作写入 audit_log 表（使用调用方传入的事务或连接）。
func (r *MySQLAuditRepository) Record(ctx context.Context, ext sqlx.ExecerContext, entry AuditEntry) error {
	detailBytes, err := json.Marshal(entry.Detail)
	if err != nil {
		return err
	}
	const q = `
		INSERT INTO audit_log (actor_user_id, actor_service, action, target_type, target_id, detail_json, request_id)
		VALUES (?, ?, ?, ?, ?, ?, ?)`
	_, err = ext.ExecContext(ctx, q,
		entry.ActorUserID,
		entry.ActorService,
		entry.Action,
		entry.TargetType,
		entry.TargetID,
		string(detailBytes),
		entry.RequestID,
	)
	return err
}

// AuditLogView 为管理员只读查询审计日志的脱敏 DTO（对应 §6.1 GET /admin/audit）。
type AuditLogView struct {
	ID         string    `json:"id"`
	ActorName  string    `json:"actorName"`
	Action     string    `json:"action"`
	TargetType string    `json:"targetType"`
	TargetID   string    `json:"targetId"`
	Detail     string    `json:"detail"`
	CreatedAt  time.Time `json:"createdAt"`
}

// ListAuditLogs 分页查询只增审计日志（按时间倒序，禁止修改/删除）。
func (r *MySQLAuditRepository) ListAuditLogs(ctx context.Context, db *sqlx.DB, page, size int) ([]AuditLogView, int64, error) {
	if page <= 0 {
		page = 1
	}
	if size <= 0 || size > 100 {
		size = 20
	}
	var total int64
	if err := db.GetContext(ctx, &total, `SELECT COUNT(*) FROM audit_log`); err != nil {
		return nil, 0, err
	}
	offset := (page - 1) * size
	const q = `
		SELECT a.id, COALESCE(u.display_name, a.actor_service, 'system') AS actor_name,
			a.action, a.target_type, a.target_id, CAST(a.detail_json AS CHAR) AS detail, a.created_at
		FROM audit_log a
		LEFT JOIN app_user u ON u.id = a.actor_user_id
		ORDER BY a.id DESC
		LIMIT ? OFFSET ?`
	var rows []struct {
		ID         uint64    `db:"id"`
		ActorName  string    `db:"actor_name"`
		Action     string    `db:"action"`
		TargetType string    `db:"target_type"`
		TargetID   uint64    `db:"target_id"`
		Detail     string    `db:"detail"`
		CreatedAt  time.Time `db:"created_at"`
	}
	if err := db.SelectContext(ctx, &rows, q, size, offset); err != nil {
		return nil, 0, err
	}
	out := make([]AuditLogView, 0, len(rows))
	for _, row := range rows {
		out = append(out, AuditLogView{
			ID:         strconv.FormatUint(row.ID, 10),
			ActorName:  row.ActorName,
			Action:     row.Action,
			TargetType: row.TargetType,
			TargetID:   strconv.FormatUint(row.TargetID, 10),
			Detail:     row.Detail,
			CreatedAt:  row.CreatedAt.UTC(),
		})
	}
	return out, total, nil
}
