package submission

import (
	"context"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// ResolvedContext 为校验权限后解析出的不可变提交上下文快照（对应 BR-03、§4.8.1）。
type ResolvedContext struct {
	ContextType        protocol.ContextType
	ProblemVersionID   uint64
	VersionContentHash string
	EnvironmentDigest  string
	ExamID             *uint64
	ExamRecordID       *uint64
	PaperItemID        *uint64
	AllowedLanguages   []protocol.Language
	HasProblemAccess   bool
	IsExamMember       bool
	ExamWindowOpen     bool
}

// SubmissionContextResolver 解析练习/考试上下文并按锁顺序锁定相关记录（对应 A01、§4.8.1）。
type SubmissionContextResolver interface {
	ResolveForSubmit(ctx context.Context, tx *sqlx.Tx, userID uint64, cmd SubmitCommand, dbNow time.Time) (*ResolvedContext, error)
	EnsureExamRecord(ctx context.Context, tx *sqlx.Tx, examID, userID uint64, dbNow time.Time) (uint64, error)
}

// SubmissionRepository 定义提交、首个执行尝试与 Outbox 同事务持久化接口（对应 D02、§5.3.11）。
type SubmissionRepository interface {
	FindByUserAndKey(ctx context.Context, ext sqlx.QueryerContext, userID uint64, idempotencyKey string) (*Submission, error)
	LockUserAndGuardForSubmit(ctx context.Context, tx *sqlx.Tx, userID uint64) (lastSubmitAt *time.Time, userPending int, maxGlobal int, globalPending int, err error)
	SaveWithAttemptAndOutbox(ctx context.Context, tx *sqlx.Tx, sub *Submission, dbNow time.Time) (attemptID uint64, err error)
	FindViewDetail(ctx context.Context, submissionID uint64) (*SubmissionViewRecord, error)
	ListViews(ctx context.Context, filter ListFilter) ([]SubmissionListItemDTO, int64, error)
}

// SubmissionViewRecord 为带权限过滤所需的数据库只读投影（对应 S04、§5.4）。
type SubmissionViewRecord struct {
	Submission
	ProblemID      uint64
	ProblemTitle   string
	VersionNo      uint32
	Limits         protocol.ExecutionLimits
	TotalCaseCount int
	ExamID         *uint64
	ExamTitle      *string
	ExamOwnerID    *uint64
	ActivePhase    *protocol.JudgePhase
	CompileLog     *string
	Cases          []CaseResultView
	Attempts       []AttemptView
}

// ListFilter 定义提交列表查询条件（对应 §6.1 GET /submissions）。
type ListFilter struct {
	ViewerUserID uint64
	ViewerRole   protocol.UserRole
	ContextType  *protocol.ContextType
	Status       *protocol.SubmissionStatus
	Verdict      *protocol.Verdict
	ExamID       *uint64
	ProblemID    *uint64
	Page         int
	Size         int
}

// OutboxRepository 定义 Outbox 事件领取与投递状态更新接口（对应 §4.8.2、§5.3.14）。
type OutboxRepository interface {
	ClaimPendingBatch(ctx context.Context, token string, dbNow time.Time, leaseUntil time.Time, limit int) ([]OutboxEvent, error)
	MarkSent(ctx context.Context, eventID uint64, token string, sentAt time.Time) error
	RescheduleOnError(ctx context.Context, eventID uint64, token string, nextPublishAt time.Time) error
}
