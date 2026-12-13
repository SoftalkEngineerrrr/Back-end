package protocol

// UserRole 定义系统用户主角色（对应 §3.1 角色与权限边界、§5.3.1 app_user.role）。
type UserRole string

const (
	RoleStudent UserRole = "STUDENT"
	RoleTeacher UserRole = "TEACHER"
	RoleAdmin   UserRole = "ADMIN"
)

// UserStatus 定义账户启用状态（对应 §5.3.1 app_user.status）。
type UserStatus string

const (
	UserStatusActive   UserStatus = "ACTIVE"
	UserStatusDisabled UserStatus = "DISABLED"
)

// ProblemVisibility 定义题目可见性（对应 §5.3.3 problem.visibility）。
type ProblemVisibility string

const (
	VisibilityPublic  ProblemVisibility = "PUBLIC"
	VisibilityPrivate ProblemVisibility = "PRIVATE"
)

// ProblemStatus 定义题目生命周期状态（对应 §5.3.3 problem.status）。
type ProblemStatus string

const (
	ProblemActive   ProblemStatus = "ACTIVE"
	ProblemArchived ProblemStatus = "ARCHIVED"
)

// VersionStatus 定义题目版本状态（对应 §3.4 UC-02、§5.3.4 problem_version.status）。
type VersionStatus string

const (
	VersionDraft      VersionStatus = "DRAFT"
	VersionValidating VersionStatus = "VALIDATING"
	VersionReady      VersionStatus = "READY"
)

// Difficulty 定义题目难度（对应 §5.3.4 problem_version.difficulty）。
type Difficulty string

const (
	DifficultyEasy   Difficulty = "EASY"
	DifficultyMedium Difficulty = "MEDIUM"
	DifficultyHard   Difficulty = "HARD"
)

// CheckerType 定义输出比对器类型（对应 §4.8.4、§5.3.4 problem_version.checker_type）。
type CheckerType string

const (
	CheckerExact  CheckerType = "EXACT"
	CheckerTokens CheckerType = "TOKENS"
)

// PaperStatus 定义试卷状态（对应 §5.3.6 paper.status）。
type PaperStatus string

const (
	PaperDraft  PaperStatus = "DRAFT"
	PaperSealed PaperStatus = "SEALED"
)

// ExamState 定义考试状态机（对应 §4.8 T01 考试状态图、§5.3.8 exam.state）。
type ExamState string

const (
	ExamDraft     ExamState = "DRAFT"
	ExamScheduled ExamState = "SCHEDULED"
	ExamRunning   ExamState = "RUNNING"
	ExamGrading   ExamState = "GRADING"
	ExamClosed    ExamState = "CLOSED"
	ExamCanceled  ExamState = "CANCELED"
)

// FeedbackPolicy 定义考试反馈策略（对应 §5.3.8 exam.feedback_policy，P0 仅支持 VERDICT_ONLY）。
type FeedbackPolicy string

const (
	FeedbackVerdictOnly FeedbackPolicy = "VERDICT_ONLY"
)

// ContextType 定义代码提交上下文（对应 §5.3.11 submission.context_type）。
type ContextType string

const (
	ContextPractice   ContextType = "PRACTICE"
	ContextExam       ContextType = "EXAM"
	ContextValidation ContextType = "VALIDATION"
)

// SubmissionStatus 定义逻辑提交任务状态机（对应 §4.8 T02、§5.3.11 submission.status）。
type SubmissionStatus string

const (
	SubmissionQueued    SubmissionStatus = "QUEUED"
	SubmissionRunning   SubmissionStatus = "RUNNING"
	SubmissionRetryWait SubmissionStatus = "RETRY_WAIT"
	SubmissionFinished  SubmissionStatus = "FINISHED"
	SubmissionFailed    SubmissionStatus = "FAILED"
)

// AttemptStatus 定义单次评测执行尝试状态机（对应 §4.8 T02、§5.3.12 judge_attempt.status）。
type AttemptStatus string

const (
	AttemptCreated     AttemptStatus = "CREATED"
	AttemptLeased      AttemptStatus = "LEASED"
	AttemptSucceeded   AttemptStatus = "SUCCEEDED"
	AttemptInfraFailed AttemptStatus = "INFRA_FAILED"
	AttemptExpired     AttemptStatus = "EXPIRED"
)

// JudgePhase 定义执行尝试的细粒度阶段（对应 §4.8 T02 注释、§5.3.12 judge_attempt.phase）。
type JudgePhase string

const (
	PhasePreparing JudgePhase = "PREPARING"
	PhaseCompiling JudgePhase = "COMPILING"
	PhaseRunning   JudgePhase = "RUNNING"
	PhaseReporting JudgePhase = "REPORTING"
)

// Verdict 定义评测判定结果（对应 §4.8.4 评测流程与判定、§5.3.11-5.3.13）。
type Verdict string

const (
	VerdictAC          Verdict = "AC"
	VerdictWA          Verdict = "WA"
	VerdictCE          Verdict = "CE"
	VerdictTLE         Verdict = "TLE"
	VerdictMLE         Verdict = "MLE"
	VerdictRE          Verdict = "RE"
	VerdictOLE         Verdict = "OLE"
	VerdictSystemError Verdict = "SYSTEM_ERROR"
)

// OutboxStatus 定义 Outbox 事件投递状态（对应 §5.3.14 outbox_event.status）。
type OutboxStatus string

const (
	OutboxPending    OutboxStatus = "PENDING"
	OutboxPublishing OutboxStatus = "PUBLISHING"
	OutboxSent       OutboxStatus = "SENT"
)

// OutboxEventType 定义 Outbox 事件类型（对应 §5.3.14 outbox_event.event_type）。
type OutboxEventType string

const (
	EventJudgeRequested OutboxEventType = "JUDGE_REQUESTED"
)

// ArtifactKind 定义内部测试数据下载类型（对应 §6.2 GET /internal/v1/attempts/{id}/artifacts/{caseId}/{kind}）。
type ArtifactKind string

const (
	ArtifactInput    ArtifactKind = "input"
	ArtifactExpected ArtifactKind = "expected"
)

// Language 定义受支持的编程语言（与前端 LANGUAGE_OPTIONS 保持一致，考试可按 allowed_languages 限制子集）。
type Language string

const (
	LangCPP17  Language = "CPP17"
	LangC11    Language = "C11"
	LangPY3    Language = "PY3"
	LangJAVA17 Language = "JAVA17"
)

// IsSupportedLanguage 判断语言是否在系统支持集合中。
func IsSupportedLanguage(lang Language) bool {
	switch lang {
	case LangCPP17, LangC11, LangPY3, LangJAVA17:
		return true
	default:
		return false
	}
}

// AllLanguages 返回系统默认支持的全部语言列表。
func AllLanguages() []Language {
	return []Language{LangCPP17, LangC11, LangPY3, LangJAVA17}
}

// IsValidUserRole 判断用户角色枚举是否合法。
func IsValidUserRole(role UserRole) bool {
	switch role {
	case RoleStudent, RoleTeacher, RoleAdmin:
		return true
	default:
		return false
	}
}

// IsValidDifficulty 判断题目难度枚举是否合法。
func IsValidDifficulty(d Difficulty) bool {
	switch d {
	case DifficultyEasy, DifficultyMedium, DifficultyHard:
		return true
	default:
		return false
	}
}

// IsValidCheckerType 判断比对器类型枚举是否合法。
func IsValidCheckerType(c CheckerType) bool {
	switch c {
	case CheckerExact, CheckerTokens:
		return true
	default:
		return false
	}
}

// IsValidVisibility 判断题目可见性枚举是否合法。
func IsValidVisibility(v ProblemVisibility) bool {
	switch v {
	case VisibilityPublic, VisibilityPrivate:
		return true
	default:
		return false
	}
}

// IsValidJudgePhase 判断评测阶段枚举是否合法。
func IsValidJudgePhase(p JudgePhase) bool {
	switch p {
	case PhasePreparing, PhaseCompiling, PhaseRunning, PhaseReporting:
		return true
	default:
		return false
	}
}

// IsValidReportVerdict 判断 Worker 正常结果回报允许的判定枚举（禁止 SYSTEM_ERROR 走 /result，ISSUE-010）。
func IsValidReportVerdict(v Verdict) bool {
	switch v {
	case VerdictAC, VerdictWA, VerdictCE, VerdictTLE, VerdictMLE, VerdictRE, VerdictOLE:
		return true
	default:
		return false
	}
}

// IsValidCaseVerdict 判断单测试点结果允许的判定枚举（对应 case_result.chk_case_result_verdict）。
func IsValidCaseVerdict(v Verdict) bool {
	switch v {
	case VerdictAC, VerdictWA, VerdictTLE, VerdictMLE, VerdictRE, VerdictOLE:
		return true
	default:
		return false
	}
}
