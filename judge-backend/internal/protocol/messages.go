package protocol

import "time"

// ExecutionLimits 定义单次评测编译与运行资源限制（对应 NFR-03、§4.8.5、§5.3.4）。
type ExecutionLimits struct {
	TimeLimitMS      uint32 `json:"timeLimitMs"`
	WallLimitMS      uint32 `json:"wallLimitMs"`
	MemoryLimitKB    uint32 `json:"memoryLimitKb"`
	OutputLimitBytes uint32 `json:"outputLimitBytes"`
}

// OutboxMessage 为主应用通过 RabbitMQ 投递给 Worker 的轻量唤醒消息（对应 §4.8.2、§5.3.14）。
// 严格不包含源码、隐藏测试数据或服务令牌。
type OutboxMessage struct {
	EventID       string    `json:"eventId"`
	AttemptID     string    `json:"attemptId"`
	SchemaVersion uint16    `json:"schemaVersion"`
	CreatedAt     time.Time `json:"createdAt"`
}

// TestCaseMeta 描述单个测试点的脱敏元数据与内容哈希（对应 §5.3.5、§6.2）。
type TestCaseMeta struct {
	TestCaseID    string `json:"testCaseId"`
	Ordinal       uint16 `json:"ordinal"`
	IsSample      bool   `json:"isSample"`
	InputHash     string `json:"inputHash"`
	ExpectedHash  string `json:"expectedHash"`
	InputBytes    uint32 `json:"inputBytes"`
	ExpectedBytes uint32 `json:"expectedBytes"`
}

// ClaimRequest 为 Worker 调用 POST /internal/v1/attempts/{id}/claim 的请求体（对应 §6.2）。
type ClaimRequest struct {
	WorkerID string `json:"workerId" binding:"required,max=64"`
}

// ClaimResponse 为原子领取成功后返回给 Worker 的执行上下文与短期租约令牌（对应 S02、§6.2）。
type ClaimResponse struct {
	AttemptID          string          `json:"attemptId"`
	SubmissionID       string          `json:"submissionId"`
	LeaseToken         string          `json:"leaseToken"`
	LeaseUntil         time.Time       `json:"leaseUntil"`
	Language           Language        `json:"language"`
	SourceCode         string          `json:"sourceCode"`
	VersionContentHash string          `json:"versionContentHash"`
	EnvironmentDigest  string          `json:"environmentDigest"`
	CheckerType        CheckerType     `json:"checkerType"`
	Limits             ExecutionLimits `json:"limits"`
	TestCases          []TestCaseMeta  `json:"testCases"`
}

// HeartbeatRequest 为 Worker 续约请求体（对应 §6.2 POST /internal/v1/attempts/{id}/heartbeat）。
type HeartbeatRequest struct {
	LeaseToken string `json:"leaseToken" binding:"required"`
}

// HeartbeatResponse 返回续约后的新租约截止时间（dbNow + 30s）。
type HeartbeatResponse struct {
	LeaseUntil time.Time `json:"leaseUntil"`
}

// PhaseUpdateRequest 为 Worker 上报执行阶段（对应 §6.2 POST /internal/v1/attempts/{id}/phase）。
type PhaseUpdateRequest struct {
	LeaseToken string     `json:"leaseToken" binding:"required"`
	Phase      JudgePhase `json:"phase" binding:"required"`
}

// CaseResultReport 为 Worker 上报的单个测试点执行事实（对应 §5.3.13、§6.2）。
type CaseResultReport struct {
	TestCaseID          string  `json:"testCaseId" binding:"required"`
	Verdict             Verdict `json:"verdict" binding:"required"`
	CPUMS               uint32  `json:"cpuMs"`
	WallMS              uint32  `json:"wallMs"`
	MemoryKB            uint32  `json:"memoryKb"`
	ExitCode            *int    `json:"exitCode,omitempty"`
	TermSignal          *uint16 `json:"termSignal,omitempty"`
	OutputHash          *string `json:"outputHash,omitempty"`
	SampleOutputPreview *string `json:"sampleOutputPreview,omitempty"` // 仅公开样例允许，最多 4 KiB
}

// ResultReportRequest 为 Worker 回报评测结果的请求体（对应 S02、§6.2 POST /internal/v1/attempts/{id}/result）。
type ResultReportRequest struct {
	LeaseToken  string             `json:"leaseToken" binding:"required"`
	Verdict     Verdict            `json:"verdict" binding:"required"`
	CompileLog  *string            `json:"compileLog,omitempty"` // 截断至 64 KiB 并清除主机路径
	ReportHash  string             `json:"reportHash" binding:"required,len=64"`
	CaseResults []CaseResultReport `json:"caseResults"`
}

// ResultReportResponse 返回结果回报的幂等状态（对应 S02：accepted / stale / duplicate）。
type ResultReportResponse struct {
	Status string `json:"status"`
}

// InfraFailureRequest 为 Worker 上报基础设施故障的请求体（对应 §6.2 POST /internal/v1/attempts/{id}/infra-failure）。
type InfraFailureRequest struct {
	LeaseToken     string     `json:"leaseToken" binding:"required"`
	InfraErrorCode string     `json:"infraErrorCode" binding:"required,max=64"`
	Phase          JudgePhase `json:"phase" binding:"required"`
	Message        string     `json:"message" binding:"max=512"`
}
