package judge

import (
	"context"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// ClaimedAttemptContext 包含原子领取后构建 ClaimResponse 所需的完整提交与题目版本元数据（对应 S02、§6.2）。
type ClaimedAttemptContext struct {
	AttemptID          uint64
	SubmissionID       uint64
	ProblemVersionID   uint64
	Language           protocol.Language
	SourceCode         string
	VersionContentHash string
	EnvironmentDigest  string
	CheckerType        protocol.CheckerType
	Limits             protocol.ExecutionLimits
	TestCases          []protocol.TestCaseMeta
}

// AttemptStatusSnapshot 用于结果回报时的 fencing 校验与幂等检查（对应 §4.8.3、S02）。
type AttemptStatusSnapshot struct {
	AttemptID          uint64
	SubmissionID       uint64
	ContextType        protocol.ContextType
	ProblemVersionID   uint64
	VersionContentHash string
	IsActiveAttempt    bool
	AttemptStatus      protocol.AttemptStatus
	SubmissionStatus   protocol.SubmissionStatus
	LeaseTokenHash     *string
	LeaseUntil         *time.Time
	ReportHash         *string
}

// ArtifactAccessMeta 用于下载测试数据前校验有效租约与测试点归属（对应 §6.2 GET /attempts/{id}/artifacts/...）。
type ArtifactAccessMeta struct {
	ObjectKey string
}

// TaskFilter 定义管理员运维任务列表筛选条件（对应 UC-11、§6.1 GET /admin/judge/tasks）。
type TaskFilter struct {
	Status *protocol.SubmissionStatus
	Page   int
	Size   int
}

// AdminTaskSummary 为管理员排查故障返回的提交与最新尝试摘要（对齐前端 JudgeTaskRow，对应 UC-11、§6.1）。
type AdminTaskSummary struct {
	SubmissionID   string                    `json:"submissionId"`
	ProblemTitle   string                    `json:"problemTitle"`
	UserID         string                    `json:"userId"`
	ContextType    protocol.ContextType      `json:"contextType"`
	Status         protocol.SubmissionStatus `json:"status"`
	Phase          *protocol.JudgePhase      `json:"phase"`
	AttemptNo      uint32                    `json:"attemptNo"`
	WorkerID       *string                   `json:"workerId"`
	LeaseUntil     *time.Time                `json:"leaseUntil"`
	Verdict        *protocol.Verdict         `json:"verdict"`
	FinalVerdict   *protocol.Verdict         `json:"finalVerdict,omitempty"`
	RetryCount     uint8                     `json:"retryCount"`
	ActiveAttempt  *string                   `json:"activeAttemptId,omitempty"`
	AttemptStatus  *protocol.AttemptStatus   `json:"attemptStatus,omitempty"`
	InfraErrorCode *string                   `json:"infraErrorCode"`
	AcceptedAt     time.Time                 `json:"acceptedAt"`
	UpdatedAt      time.Time                 `json:"updatedAt"`
}

// JudgeRepository 定义评测协调与故障恢复持久化接口（对应 §4.7、§5.3.12-5.3.13）。
type JudgeRepository interface {
	ClaimAttempt(ctx context.Context, tx *sqlx.Tx, attemptID uint64, workerID, tokenHash string, dbNow, leaseUntil time.Time) (*ClaimedAttemptContext, error)
	ExtendLease(ctx context.Context, attemptID uint64, tokenHash string, dbNow, newUntil time.Time) (bool, error)
	UpdatePhase(ctx context.Context, attemptID uint64, tokenHash string, phase protocol.JudgePhase, dbNow time.Time) (bool, error)
	AuthorizeAndGetArtifact(ctx context.Context, attemptID, testCaseID uint64, kind protocol.ArtifactKind, tokenHash string, dbNow time.Time) (*ArtifactAccessMeta, error)

	LockForReport(ctx context.Context, tx *sqlx.Tx, attemptID uint64) (*AttemptStatusSnapshot, error)
	SaveCaseResultsAndFinish(ctx context.Context, tx *sqlx.Tx, snap *AttemptStatusSnapshot, req protocol.ResultReportRequest, dbNow time.Time) error
	MarkInfraFailedAndScheduleRetry(ctx context.Context, tx *sqlx.Tx, snap *AttemptStatusSnapshot, code string, dbNow time.Time, maxAutoRetries uint8) (exhausted bool, err error)

	FindExpiredActiveCandidateIDs(ctx context.Context, dbNow time.Time, limit int) ([]uint64, error)
	FindDueRetrySubmissionIDs(ctx context.Context, dbNow time.Time, limit int) ([]uint64, error)
	FindStaleCreatedAttemptIDs(ctx context.Context, threshold time.Time, limit int) ([]uint64, error)
	CreateRetryAttemptAndOutbox(ctx context.Context, tx *sqlx.Tx, submissionID uint64, dbNow time.Time) (uint64, error)
	RepublishOutboxForAttempt(ctx context.Context, tx *sqlx.Tx, attemptID uint64, dbNow time.Time) error

	ListTasks(ctx context.Context, filter TaskFilter) ([]AdminTaskSummary, int64, error)
	RecoverFailedSubmission(ctx context.Context, tx *sqlx.Tx, submissionID uint64, idempotencyKey, reason string, dbNow time.Time) (newAttemptID uint64, attemptNo uint32, currentStatus protocol.SubmissionStatus, alreadyRecovered bool, err error)
}
