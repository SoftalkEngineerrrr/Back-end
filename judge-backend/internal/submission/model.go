package submission

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// Submission 对应领域模型 Submission 与数据表 submission（§3.6、§5.3.11、D02）。
type Submission struct {
	ID                 uint64                    `db:"id"`
	UserID             uint64                    `db:"user_id"`
	ContextType        protocol.ContextType      `db:"context_type"`
	ProblemVersionID   uint64                    `db:"problem_version_id"`
	ExamRecordID       *uint64                   `db:"exam_record_id"`
	PaperItemID        *uint64                   `db:"paper_item_id"`
	Language           protocol.Language         `db:"language"`
	SourceCode         string                    `db:"source_code"`
	SourceHash         string                    `db:"source_hash"`
	IdempotencyKey     string                    `db:"idempotency_key"`
	RequestHash        string                    `db:"request_hash"`
	EnvironmentDigest  string                    `db:"environment_digest"`
	VersionContentHash string                    `db:"version_content_hash"`
	Status             protocol.SubmissionStatus `db:"status"`
	ActiveAttemptID    *uint64                   `db:"active_attempt_id"`
	FinalVerdict       *protocol.Verdict         `db:"final_verdict"`
	RetryCount         uint8                     `db:"retry_count"`
	RetryAt            *time.Time                `db:"retry_at"`
	AcceptedAt         time.Time                 `db:"accepted_at"`
	FinishedAt         *time.Time                `db:"finished_at"`
	UpdatedAt          time.Time                 `db:"updated_at"`
}

// SubmitCommand 表示一次代码提交请求载荷（对应 UC-04、§4.8.1、§6.1）。
type SubmitCommand struct {
	ProblemID  uint64
	ExamID     *uint64
	Language   protocol.Language
	SourceCode string
}

// SubmitResult 为提交接收响应 DTO（对应 §6.1 202 Accepted 与前端 SubmitResponse）。
type SubmitResult struct {
	SubmissionID string                    `json:"submissionId"`
	Status       protocol.SubmissionStatus `json:"status"`
	AcceptedAt   time.Time                 `json:"acceptedAt"`
	PollAfterMS  int                       `json:"pollAfterMs"`
	RequestID    string                    `json:"requestId"`
}

// ComputeRequestHash 计算规范化请求载荷 SHA-256（保留源码空白，不做改变程序含义的格式化，对应 §4.8.1）。
func ComputeRequestHash(cmd SubmitCommand) string {
	examPart := "none"
	if cmd.ExamID != nil {
		examPart = fmt.Sprintf("%d", *cmd.ExamID)
	}
	raw := fmt.Sprintf("p=%d|e=%s|lang=%s|code=%s", cmd.ProblemID, examPart, cmd.Language, cmd.SourceCode)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// ComputeSourceHash 计算原始 UTF-8 源码 SHA-256（对应 §5.3.11）。
func ComputeSourceHash(sourceCode string) string {
	sum := sha256.Sum256([]byte(sourceCode))
	return hex.EncodeToString(sum[:])
}

// Activate 将提交的当前活跃尝试指向 attemptID 并置为 RUNNING（对应 D02、T02）。
func (s *Submission) Activate(attemptID uint64) {
	s.ActiveAttemptID = &attemptID
	s.Status = protocol.SubmissionRunning
}

// Finish 在活跃尝试完成时将提交置为终态 FINISHED（对应 D02、T02）。
func (s *Submission) Finish(attemptID uint64, verdict protocol.Verdict, dbNow time.Time) error {
	if s.ActiveAttemptID == nil || *s.ActiveAttemptID != attemptID {
		return protocol.ErrStaleLease
	}
	if s.Status == protocol.SubmissionFinished || s.Status == protocol.SubmissionFailed {
		return protocol.ErrInvalidTransition
	}
	s.Status = protocol.SubmissionFinished
	s.FinalVerdict = &verdict
	s.FinishedAt = &dbNow
	return nil
}

// SubmissionAuthContext 封装提交准入决策所需的上下文事实（对应 §8.2 基本路径法 D1..D7）。
type SubmissionAuthContext struct {
	HasProblemAccess   bool
	IsExamContext      bool
	IsExamMember       bool
	ExamWindowOpen     bool
	AllowedLanguages   []protocol.Language
	UserPendingCount   int
	GlobalPendingCount int
	MaxGlobalPending   int
	LastSubmitAt       *time.Time
}

// SubmissionPolicy 实现提交准入纯决策逻辑（对应 D02、§8.2 V(G)=8 基本路径法）。
type SubmissionPolicy struct{}

// Validate 按 D1..D7 顺序执行纯函数校验（对应 §8.2 BP-01..BP-08）。
func (SubmissionPolicy) Validate(cmd SubmitCommand, ctx SubmissionAuthContext, dbNow time.Time) error {
	// D1: 参数合法？(源码 UTF-8 1..65536 字节，语言在受支持集合中)
	if len(cmd.SourceCode) == 0 || len(cmd.SourceCode) > protocol.MaxSourceCodeBytes || strings.TrimSpace(cmd.SourceCode) == "" {
		return fmt.Errorf("%w: sourceCode must be 1..%d bytes", protocol.ErrValidation, protocol.MaxSourceCodeBytes)
	}
	if !protocol.IsSupportedLanguage(cmd.Language) {
		return fmt.Errorf("%w: unsupported language", protocol.ErrValidation)
	}
	// D4: 有资源访问权限？
	if !ctx.HasProblemAccess {
		return protocol.ErrNotFound
	}
	// D5/D6: 考试上下文下校验名单、状态、DB 时间窗口 [start_at, end_at) 与考试允许语言
	if ctx.IsExamContext {
		if !ctx.IsExamMember {
			return protocol.ErrForbidden
		}
		if !ctx.ExamWindowOpen {
			return protocol.ErrExamNotActive
		}
		if len(ctx.AllowedLanguages) > 0 {
			allowed := false
			for _, l := range ctx.AllowedLanguages {
				if l == cmd.Language {
					allowed = true
					break
				}
			}
			if !allowed {
				return fmt.Errorf("%w: language %s not allowed in this exam", protocol.ErrValidation, cmd.Language)
			}
		}
	}
	// D7: 配额与间隔允许？(单用户最多 3 个非终态、最短 2 秒间隔、全局 < max_pending，对应 NFR-02、§4.8.6)
	if ctx.UserPendingCount >= protocol.MaxUserPendingSubmissions {
		return protocol.ErrRateLimited
	}
	if ctx.LastSubmitAt != nil && dbNow.Sub(*ctx.LastSubmitAt) < protocol.MinSubmitInterval {
		return protocol.ErrRateLimited
	}
	if ctx.MaxGlobalPending > 0 && ctx.GlobalPendingCount >= ctx.MaxGlobalPending {
		return protocol.ErrCapacityExceeded
	}
	return nil
}

// CaseResultView 为受策略过滤后返回给客户端的测试点结果 DTO（对齐前端 CaseResultView，对应 UC-05、BR-08、BR-12）。
type CaseResultView struct {
	Ordinal        uint16           `json:"ordinal"`
	Verdict        protocol.Verdict `json:"verdict"`
	CPUMS          uint32           `json:"cpuMs"`
	WallMS         uint32           `json:"wallMs,omitempty"`
	MemoryKB       uint32           `json:"memoryKb"`
	IsSample       bool             `json:"isSample"`
	ExpectedOutput *string          `json:"expectedOutput"`
	ActualOutput   *string          `json:"actualOutput"`
	Truncated      bool             `json:"truncated"`
	ExpectedKey    string           `json:"-"` // 内部制品键，绝不序列化返回前端
}

// AttemptView 对齐前端 AttemptView，展示提交的执行尝试历史与租约记录。
type AttemptView struct {
	AttemptNo      uint32                 `json:"attemptNo"`
	Status         protocol.AttemptStatus `json:"status"`
	Phase          *protocol.JudgePhase   `json:"phase"`
	WorkerID       *string                `json:"workerId"`
	LeaseUntil     *time.Time             `json:"leaseUntil"`
	Verdict        *protocol.Verdict      `json:"verdict"`
	InfraErrorCode *string                `json:"infraErrorCode"`
	StartedAt      *time.Time             `json:"startedAt"`
	FinishedAt     *time.Time             `json:"finishedAt"`
}

// SubmissionView 对齐前端 SubmissionDetail（对应 R04、S04、§6.1 GET /submissions/{id}）。
type SubmissionView struct {
	ID                 string                    `json:"id"`
	ProblemID          string                    `json:"problemId"`
	ProblemTitle       string                    `json:"problemTitle"`
	ExamID             *string                   `json:"examId"`
	ExamTitle          *string                   `json:"examTitle"`
	ContextType        protocol.ContextType      `json:"contextType"`
	Language           protocol.Language         `json:"language"`
	SourceCode         string                    `json:"sourceCode"`
	Status             protocol.SubmissionStatus `json:"status"`
	Phase              *protocol.JudgePhase      `json:"phase"`
	Verdict            *protocol.Verdict         `json:"verdict"`
	AcceptedAt         time.Time                 `json:"acceptedAt"`
	UpdatedAt          time.Time                 `json:"updatedAt"`
	FinishedAt         *time.Time                `json:"finishedAt"`
	RetryAt            *time.Time                `json:"retryAt"`
	RetryCount         uint8                     `json:"retryCount"`
	VersionNo          uint32                    `json:"versionNo"`
	VersionContentHash string                    `json:"versionContentHash"`
	EnvironmentDigest  string                    `json:"environmentDigest"`
	Limits             protocol.ExecutionLimits  `json:"limits"`
	TotalCaseCount     int                       `json:"totalCaseCount"`
	Cases              []CaseResultView          `json:"cases"`
	Attempts           []AttemptView             `json:"attempts"`
	CompileLog         *string                   `json:"compileLog"`
	VerdictReason      *string                   `json:"verdictReason"`
	PollAfterMS        int                       `json:"pollAfterMs"`
	PolicyNote         *string                   `json:"policyNote"`
}

// SubmissionListItemDTO 对齐前端 SubmissionListItem（对应 GET /submissions）。
type SubmissionListItemDTO struct {
	ID           string                    `json:"id"`
	ProblemID    string                    `json:"problemId"`
	ProblemTitle string                    `json:"problemTitle"`
	ExamTitle    *string                   `json:"examTitle"`
	ContextType  protocol.ContextType      `json:"contextType"`
	Status       protocol.SubmissionStatus `json:"status"`
	Verdict      *protocol.Verdict         `json:"verdict"`
	AcceptedAt   time.Time                 `json:"acceptedAt"`
	Language     protocol.Language         `json:"language"`
}

// OutboxEvent 对应数据表 outbox_event（§4.8.2、§5.3.14）。
type OutboxEvent struct {
	ID              uint64                   `db:"id"`
	JudgeAttemptID  uint64                   `db:"judge_attempt_id"`
	EventType       protocol.OutboxEventType `db:"event_type"`
	SchemaVersion   uint16                   `db:"schema_version"`
	Status          protocol.OutboxStatus    `db:"status"`
	PublishAttempts uint32                   `db:"publish_attempts"`
	NextPublishAt   time.Time                `db:"next_publish_at"`
	PublishLease    *time.Time               `db:"publish_lease_until"`
	PublishToken    *string                  `db:"publish_token"`
	SentAt          *time.Time               `db:"sent_at"`
	CreatedAt       time.Time                `db:"created_at"`
}
