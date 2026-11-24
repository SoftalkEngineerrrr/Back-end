package logging

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"

	"github.com/jmoiron/sqlx"
)

type ctxKey string

const (
	requestIDKey    ctxKey = "requestId"
	submissionIDKey ctxKey = "submissionId"
	attemptIDKey    ctxKey = "attemptId"
)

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
