package judge

import (
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// JudgeAttempt 对应领域模型 JudgeAttempt 与数据表 judge_attempt（§3.6、§5.3.12、D02）。
type JudgeAttempt struct {
	ID             uint64                 `db:"id"`
	SubmissionID   uint64                 `db:"submission_id"`
	AttemptNo      uint32                 `db:"attempt_no"`
	Status         protocol.AttemptStatus `db:"status"`
	Phase          *protocol.JudgePhase   `db:"phase"`
	WorkerID       *string                `db:"worker_id"`
	LeaseTokenHash *string                `db:"lease_token_hash"`
	LeaseUntil     *time.Time             `db:"lease_until"`
	Verdict        *protocol.Verdict      `db:"verdict"`
	InfraErrorCode *string                `db:"infra_error_code"`
	ReportHash     *string                `db:"report_hash"`
	CompileLog     *string                `db:"compile_log"`
	CreatedAt      time.Time              `db:"created_at"`
	StartedAt      *time.Time             `db:"started_at"`
	FinishedAt     *time.Time             `db:"finished_at"`
	LastDispatchAt *time.Time             `db:"last_dispatch_at"`
}

// CaseResult 对应领域模型 CaseResult 与数据表 case_result（§3.6、§5.3.13）。
type CaseResult struct {
	ID                  uint64           `db:"id"`
	JudgeAttemptID      uint64           `db:"judge_attempt_id"`
	TestCaseID          uint64           `db:"test_case_id"`
	Verdict             protocol.Verdict `db:"verdict"`
	CPUMS               uint32           `db:"cpu_ms"`
	WallMS              uint32           `db:"wall_ms"`
	MemoryKB            uint32           `db:"memory_kb"`
	ExitCode            *int             `db:"exit_code"`
	TermSignal          *uint16          `db:"term_signal"`
	OutputHash          *string          `db:"output_hash"`
	SampleOutputPreview *string          `db:"sample_output_preview"`
}

// Claim 在领域层将 CREATED attempt 置为 LEASED（对应 D02、T02）。
func (a *JudgeAttempt) Claim(workerID, tokenHash string, until, dbNow time.Time) error {
	if a.Status != protocol.AttemptCreated {
		return protocol.ErrInvalidTransition
	}
	phase := protocol.PhasePreparing
	a.Status = protocol.AttemptLeased
	a.Phase = &phase
	a.WorkerID = &workerID
	a.LeaseTokenHash = &tokenHash
	a.LeaseUntil = &until
	a.StartedAt = &dbNow
	return nil
}

// Expire 将超时租约的 attempt 标记为 EXPIRED（对应 D02、T02）。
func (a *JudgeAttempt) Expire(dbNow time.Time) error {
	if a.Status != protocol.AttemptLeased {
		return protocol.ErrInvalidTransition
	}
	a.Status = protocol.AttemptExpired
	a.FinishedAt = &dbNow
	return nil
}

// HashLeaseToken 使用 SHA-256 摘要存储租约令牌，服务端不存明文令牌（对应 §4.8.3、§5.3.12）。
func HashLeaseToken(rawToken string) string {
	sum := sha256.Sum256([]byte(rawToken))
	return hex.EncodeToString(sum[:])
}

// ValidationCompletionHook 在 VALIDATION 上下文提交进入终态时回调题库版本状态机（对应 §5.3.4、A03）。
type ValidationCompletionHook interface {
	OnValidationFinished(ctx interface{}, tx interface{}, versionID uint64, expectedContentHash string, verdict protocol.Verdict, dbNow time.Time) error
}
