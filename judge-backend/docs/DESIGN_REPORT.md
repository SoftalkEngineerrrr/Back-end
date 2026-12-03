# 在线编程评测与考试平台 Go 后端框架与接口设计报告

本报告依据《在线编程评测与考试平台 系统分析与设计（Go 后端设计基线 v1.1）》编写，系统阐述 `Back-end/judge-backend` 下全部 Go 源码文件的职责边界、接口与函数定义、设计文档严格参考依据以及关键工程设计理由。

---

## 1. 总体架构与目录映射

后端采用单个 Go Module（`go.mod`）与模块化单体加独立执行器架构，提供 4 个二进制入口：`cmd/api`（主应用）、`cmd/worker`（独立评测执行器）、`cmd/server`（单机一体化联调入口，支持 `EMBED_WORKER=true` 与 `memory://` 队列）及 `cmd/seed`（幂等演示数据初始化 CLI）（对应 §4.1 方案 B、§4.2 ADR-01/ADR-09、§4.3 P01 逻辑架构包图、§7.5 目录规划）。核心依赖约束如下：

- **单向依赖原则**：`handler.go`（边界层）仅负责认证解析、DTO 绑定与错误映射；`service.go`（控制层）协调显式事务、锁顺序与窄接口调用；`model.go`（领域层）仅包含纯 Go 结构体与领域规则方法，不引入 `*gin.Context`、MQ 或数据库句柄；`mysql/repository.go`（基础设施实现）封装表级 SQL 与 `RowsAffected()` 检查，禁止跨模块直接读写内部状态。
- **共享协议隔离**：`internal/protocol` 仅定义枚举、错误码与主应用/Worker 通信 DTO，不导入任何业务实现包（对应 §7.5）。
- **数据精度与时间基准**：所有主键采用 `uint64`（对应 `BIGINT UNSIGNED`），REST JSON 统一输出十进制字符串以避免 JavaScript 大整数精度丢失；分数使用 `DECIMAL(8,2)` 字符串或整数分计算，禁用 `float64`；所有资格、租约与状态时间判断一律读取数据库 UTC 时间 `UTC_TIMESTAMP(3)`（对应 BR-01、§4.2、§5.1）。

---

## 2. 共享协议层（`internal/protocol`）

### 2.1 `internal/protocol/enums.go`

- **包含类型**：`UserRole`、`UserStatus`、`ProblemVisibility`、`ProblemStatus`、`VersionStatus`、`Difficulty`、`CheckerType`、`PaperStatus`、`ExamState`、`FeedbackPolicy`、`ContextType`、`SubmissionStatus`、`AttemptStatus`、`JudgePhase`、`Verdict`、`OutboxStatus`、`OutboxEventType`、`ArtifactKind`、`Language`。
- **严格参考**：§3.1 角色定义、§4.8 T01 考试状态图与 T02 提交/执行尝试状态图、§4.8.4 八类判定定义、§5.3.1–5.3.14 各表状态枚举约束、§6.2 内部制品下载路径参数。
- **设计理由**：通过强类型字符串常量替代裸字符串，在编译期约束状态机枚举值，同时保持与 MySQL `VARCHAR` 枚举列及 JSON 协议字段的零转换映射。

### 2.2 `internal/protocol/errors.go`

- **核心类型与函数**：
  - `AppError` 结构体与 `NewAppError(httpStatus int, code, message string, err error) *AppError`：携带稳定业务错误码、HTTP 状态码与可选 `RetryAfter`。
  - `ErrorResponse` 结构体：包含 `code`、`message`、`requestId`。
  - `MapErrorToHTTP(err error) (status int, code, message string, retryAfter int)`：基于 `errors.Is` 与 `errors.As` 将领域哨兵错误（`ErrUnauthorized`、`ErrForbidden`、`ErrNotFound`、`ErrIdempotencyConflict`、`ErrConflict`、`ErrValidation`、`ErrRateLimited`、`ErrCapacityExceeded`、`ErrStaleLease` 等）统一映射为 HTTP 401/403/404/409/422/429/500。
- **严格参考**：§4.2 Go 应用边界与依赖组装、§6.1 REST 约定。
- **设计理由**：领域层与服务层只返回显式 `error`，完全不感知 HTTP 状态码；由边界层集中映射错误并附带 `requestId`，既保证错误码稳定可测，又避免数据库死锁或内部异常堆栈泄露给前端。

### 2.3 `internal/protocol/messages.go`

- **包含类型**：`ExecutionLimits`、`OutboxMessage`、`TestCaseMeta`、`ClaimRequest`、`ClaimResponse`、`HeartbeatRequest`、`HeartbeatResponse`、`PhaseUpdateRequest`、`CaseResultReport`、`ResultReportRequest`、`ResultReportResponse`、`InfraFailureRequest`。
- **严格参考**：§4.8.2 Outbox 唤醒消息约定、§4.8.3 领取/租约/幂等回报协议、S02 序列图、§6.2 内部评测接口契约。
- **设计理由**：`OutboxMessage` 仅携带 `eventId`、`attemptId`、`schemaVersion`、`createdAt`，不携带源码、隐藏测试点或令牌，防止消息队列成为数据泄露或权限绕过通道；Worker 必须通过 `ClaimResponse` 获取一次性随机 `leaseToken`，并在后续心跳、阶段上报、制品下载和结果回写中持续携带该令牌完成 fencing 校验。

---

## 3. 基础设施层（`internal/platform`）

### 3.1 `internal/platform/mysql/db.go`

| 函数 / 类型 | 含义 | 严格参考 | 设计理由 |
| :--- | :--- | :--- | :--- |
| `NewDB(ctx, cfg) (*sqlx.DB, error)` | 初始化连接池并设置会话隔离级别为 `READ COMMITTED` | §4.2、§5.1 | 避免 `REPEATABLE READ` 下的间隙锁放大与快照陈旧，确保并发配额计数读取最新已提交数据 |
| `WithTx(ctx, db, fn) error` | 显式开启事务，配合 `defer Rollback()` 与 panic 安全回滚后提交 | §4.2 Go 显式事务 | 强制短事务原子性，防止错误分支遗漏回滚或连接泄漏 |
| `NowUTC(ctx, ext) (time.Time, error)` | 查询数据库 `UTC_TIMESTAMP(3)` | BR-01、§4.2、§5.1 | 消除多节点或客户端本地时钟偏差对考试截止与租约过期的判定影响 |

### 3.2 `internal/platform/rabbitmq/mq.go`

| 接口 / 函数 | 含义 | 严格参考 | 设计理由 |
| :--- | :--- | :--- | :--- |
| `Publisher` (`Publish`, `Close`) | 主应用 Outbox 投递器使用的窄发布接口 | P01、§4.2 ADR-02、S01 | 解耦业务投递循环与底层 AMQP 驱动，便于单元测试使用 fake 替代 |
| `Consumer` (`Consume`, `Close`) | Worker 使用的队列消费接口 | §4.2、§4.8.3 | 屏蔽重连与 QoS 细节，向上层暴露干净的消息处理回调 |
| `Client.Publish` | 发送持久化消息并等待 Broker Publisher Confirm | §4.2、§4.8.2 | 确保消息已落盘到 RabbitMQ 才允许 Outbox 标记 `SENT`，消除投递黑洞 |
| `Client.Consume` / `consumeOnce` | 设置 `PrefetchCount=2`、手动 ACK/Nack 与指数退避重连 | §4.2、§4.8.3、§4.8.6 | 防止 Worker 无界预取导致内存膨胀或饥饿，内部 API 不可用时延迟重投 |

### 3.3 `internal/platform/artifact/store.go`

| 接口 / 函数 | 含义 | 严格参考 | 设计理由 |
| :--- | :--- | :--- | :--- |
| `Store` (`PutTemp`, `CommitFromTemp`, `Open`, `CleanupOrphanTemp`) | 测试数据制品内容寻址存储接口 | P01、§4.7、§5.3.5 | 将测试点文件与主应用磁盘布局隔离，禁止向学生或沙箱暴露宿主机路径 |
| `LocalFSStore.PutTemp` | 限流写入临时文件并同步计算字节数与 SHA-256 | §5.3.5 | 上传阶段即校验大小上限（1 MiB）与摘要，避免超大文件打满存储 |
| `LocalFSStore.CommitFromTemp` | 按 SHA-256 前缀原子移入只读对象区（`0440`） | §5.3.5 | 实现内容去重与不可变只读保障，支撑版本发布后数据可复现（NFR-07） |
| `LocalFSStore.CleanupOrphanTemp` | 清理超时的孤立临时上传文件 | §5.3.5 | 防止上传中断或校验失败遗留垃圾文件 |

### 3.4 `internal/platform/logging/logger.go`

| 接口 / 函数 | 含义 | 严格参考 | 设计理由 |
| :--- | :--- | :--- | :--- |
| `NewLogger` / `WithRequestID` / `WithTraceIDs` / `FromContext` | 结构化 JSON 日志器与链路追踪上下文字段注入 | NFR-09、§4.2、§9.2 | 用 `requestId`、`submissionId`、`attemptId` 串联请求与多次执行历史，禁止打印凭据或源码 |
| `AuditRepository` (`Record`) 与 `MySQLAuditRepository` | 敏感操作只增审计接口与 `audit_log` 写入实现 | UC-10/11、§5.3.15 | 仅提供新增方法而不提供更新/删除，满足教考关键操作的可追溯与不可抵赖要求 |

---

## 4. 身份与会话模块（`internal/identity`）

### 4.1 `internal/identity/model.go`

- `User`、`Session`、`AuthPrincipal` 结构体：分别映射 `app_user`、`web_session` 与鉴权后上下文主体（§3.6、§5.3.1–5.3.2）。
- `NormalizeUsername(raw string) string`：登录名去首尾空白并转小写，保证归一化唯一索引语义（§5.1、§5.3.1）。
- `(u *User) IsActive() bool` 与 `(s *Session) IsValid(dbNow time.Time) bool`：在领域层统一校验账户启用状态与基于数据库时间的会话有效性（UC-01、S06）。

### 4.2 `internal/identity/repository.go`

- `UserRepository`（`FindByUsername`, `FindByID`, `Create`, `UpdateStatus`）：用户表窄接口（§4.7）。
- `SessionRepository`（`Create`, `FindValidByTokenHash`, `RevokeByTokenHash`, `RevokeAllByUserID`）：服务端会话窄接口，仅存储 `token_hash` 而不保存原始随机令牌（§5.3.2）。
- `PasswordEncoder`（`Hash`, `Verify`）与 `BcryptEncoder`：封装 `golang.org/x/crypto/bcrypt` 密码编码实现（§4.2）。

### 4.3 `internal/identity/service.go`

| 方法 | 含义 | 严格参考 | 设计理由 |
| :--- | :--- | :--- | :--- |
| `Login(ctx, username, password)` | 校验账户与密码，生成 `crypto/rand` 随机令牌并写 `web_session` | UC-01、§4.2、§5.3.2 | 服务端有状态会话可随时撤销，统一错误提示避免用户名枚举 |
| `Logout(ctx, rawToken)` | 将当前会话 `revoked_at` 置为 DB UTC 时间 | UC-01、§6.1 | 确保退出后立即失效（FT-01） |
| `Authenticate(ctx, rawToken)` | 基于 `token_hash` 联表校验会话与账户状态 | §4.2、S06 | 每次请求实时校验账户是否被停用 |
| `CreateUser(ctx, actor, ...)` | 管理员建号并同事务写 `audit_log` | UC-10、§6.1 | P0 不开放公开注册，建号行为必须留痕 |
| `UpdateUserStatus(ctx, actor, targetUserID, status)` | 更新账户状态；停用时同事务撤销其全部有效会话并审计 | S06、§5.3.2 | 保证停用后已登录浏览器立即失去访问权限 |
| `DeriveCSRFToken` / `VerifyCSRFToken` | 基于服务端密钥与 `tokenHash` 计算 HMAC-SHA256 CSRF 令牌 | §5.3.2 | 无需在数据库额外持久化 CSRF 字段即可实现同源写保护 |

### 4.4 `internal/identity/handler.go` & `internal/identity/mysql/repository.go`

- `AuthHandler`：`Login`（设置 `HttpOnly`、`SameSite=Lax` Cookie）、`Logout`、`Me`、`AuthMiddleware`、`CSRFMiddleware`、`RequireRoles`（§4.7、§6.1）。
- `AdminUserHandler`：`CreateUser`、`UpdateUserStatus`（§6.1）。
- `internal/httpx`（`RespondError`、`PrincipalFromGin`、`ParsePage`、`PathUint64`）：全项目统一的 Gin 错误响应、分页归一化、路径参数解析与中性主体读写出口（§6.1），解除其他业务模块对 `identity` 包的依赖。
- `mysql.Repository` 与 `SessionRepoAdapter`：实现 `UserRepository` 与 `SessionRepository`。

---

## 5. 题库与版本模块（`internal/problem`）

### 5.1 `internal/problem/model.go`

- `Problem`、`ProblemVersion`、`TestCase`：映射 `problem`、`problem_version`、`test_case`（§5.3.3–5.3.5）。
- `ComputeContentHash(v, cases) string`：对题面、checker、四项资源限制及按 `ordinal` 排序的测试点哈希计算 SHA-256 摘要，作为版本冻结与校验一致性凭据（§5.3.4）。
- `ValidateDraftForPublish(v, cases) error`：校验 `DRAFT` 状态、题面大小上限、时间/内存/输出限制范围以及至少 1 个公开样例和 1 个隐藏测试点（UC-02、§5.3.4–5.3.5）。

### 5.2 `internal/problem/repository.go`

- `ProblemRepository`：提供公开题目分页列表、加锁读取、草稿创建与复制（`CreateDraftVersionFrom`）、乐观锁更新（`UpdateDraftVersion`）、状态流转（`MarkVersionValidating` / `MarkVersionReady` / `RevertVersionToDraft`）、当前入口切换（`SetCurrentVersion`）及测试点维护。
- `ValidationEnqueuer`（`EnqueueValidation`）：窄接口，允许 `problem` 模块在事务内触发 `VALIDATION` 提交入队而不依赖 `submission` 具体实现（R02、§5.3.4）。

### 5.3 `internal/problem/service.go`

| 服务与方法 | 含义 | 严格参考 | 设计理由 |
| :--- | :--- | :--- | :--- |
| `ProblemService.ListPublic` | 分页查询公开且激活的题目（默认 20，最大 100） | UC-03、§6.1 | 禁止无界查询，过滤私有题与未就绪草稿 |
| `ProblemService.GetPublic` | 返回当前 `READY` 题面与公开样例 | UC-03、BR-08 | 服务端主动剔除隐藏测试点与文件路径，无权统一 404 |
| `ProblemService.CreateProblem` | 创建题目及首个 `DRAFT` 版本 | UC-02、§6.1 | 新增题目默认 `PRIVATE` 且 `current_version_id` 为空，未校验前不可练习 |
| `ProblemService.ForkVersion` | 从已有版本复制新 `DRAFT` | BR-04、§6.1 | 保障 `READY` 版本不可原位修改，不破坏历史提交与考试基准 |
| `ProblemService.UpdateDraftVersion` | 基于 `revision` 乐观锁更新草稿 | §5.3.4、§6.1 | 防止教师多标签页覆盖编辑，且锁定 `VALIDATING`/`READY` 状态 |
| `ProblemService.UploadTestCase` | 先写临时区算哈希再入只读对象区，锁定草稿写入 `test_case` | §5.3.5、IT-15 | 锁父版本行防止与校验封存发生并发竞态 |
| `ProblemService.PublishProblem` | 将 `READY` 版本设为练习入口并写审计 | UC-02、§6.1 | 强制要求版本已通过参考程序 AC 校验 |
| `ReferenceValidationService.ValidateVersion` | 计算 `content_hash`、置 `VALIDATING` 并入队 `VALIDATION` 提交 | R02、§5.3.4 | 复用主评测队列与隔离沙箱，不另造第二套评测链路 |
| `ReferenceValidationService.OnValidationFinished` | 校验提交终态回调：AC 且摘要匹配转 `READY`，否则退回 `DRAFT` | §5.3.4 | 避免旧校验异步回报覆盖已改动的草稿状态 |

### 5.4 `internal/problem/handler.go` & `internal/problem/mysql/repository.go`

- `ProblemHandler`：实现 `GET /problems`、`GET /problems/{id}` 及 `/teacher/problems...`、`/teacher/problem-versions/...` 全部 REST 接口（§6.1）。
- `mysql.Repository`：通过 `FOR UPDATE` 锁定版本与题目行，实现 `revision` CAS 更新与 `ON DUPLICATE KEY UPDATE` 测试点替换。

---

## 6. 考试与阅卷模块（`internal/exam`）

### 6.1 `internal/exam/model.go`

- `Paper`、`PaperItem`、`Exam`、`ExamMember`、`ExamRecord`：映射 `paper`、`paper_item`、`exam`、`exam_member`、`exam_record`（§5.3.6–5.3.10）。
- `(e *Exam) EffectiveState(dbNow time.Time)`：按数据库 UTC 时间将 `SCHEDULED` 实时归一化为 `RUNNING`（`start_at <= dbNow < end_at`）或 `GRADING`（`dbNow >= end_at`）（T01、BR-01）。
- `(e *Exam) IsSubmissionWindowOpen(dbNow time.Time)` 与 `CanCancel(dbNow time.Time)`：封装提交时间窗口校验与开考前取消守卫（T01、BR-01）。
- `ValidateExamSchedule(startAt, endAt time.Time)`：校验 `end_at > start_at` 且总时长不超过 8 小时（§5.3.8）。

### 6.2 `internal/exam/repository.go`

- `ExamRepository`：封装试卷草稿编辑与封存、考试创建与成员替换、进入考试幂等 `UpsertExamRecordOnEnter`、补建缺考记录 `InsertMissingExamRecords` 与发布成绩关考 `CloseExamWithGrades`。
- `SubmissionQueryRepository`（`CountPendingByExam`, `ListSystemErrorIDsByExam`, `ListAcceptedRecordItems`）：为 `GradingService` 提供只读聚合窄接口，解耦 `exam` 与 `submission` 模块（§4.7、§5.4）。

### 6.3 `internal/exam/paper.go`、`exam.go` 与 `grading.go`

| 服务与方法 | 含义 | 严格参考 | 设计理由 |
| :--- | :--- | :--- | :--- |
| `ExamService.CreatePaper` / `UpdatePaperItems` | 维护草稿试卷与题项（1–20 题，`revision` 乐观锁） | UC-06、§5.3.6–5.3.7 | 试卷封存后禁止修改，修改须复制新试卷 |
| `ExamService.CreateExam` / `SetExamMembers` | 创建草稿考试并绑定受信任环境摘要与考生名单 | UC-06、§5.3.8–5.3.9 | 禁止客户端指定编译环境或反馈策略 |
| `ExamService.PublishExam` | 锁考试与试卷，校验题项去重且全 `READY`、名单非空、封存试卷并置 `SCHEDULED` | S03、UC-06 | 在单事务内冻结试卷、名单、时间与环境，确保考试公平基线（BR-04） |
| `ExamService.CancelExam` | 开考前取消考试并写审计日志 | T01、§6.1 | 开考后禁止取消，需审计留痕 |
| `ExamService.ListExamSummaries` / `GetExamDetail` | 分页查询本人参与或拥有的考试及服务端时间 | UC-07、§6.1 | 前端倒计时仅做展示校准，未开始不泄露题面 |
| `ExamService.EnterExam` | 校验名单与已开考状态，幂等创建/复用唯一 `exam_record` | UC-07、S05 | 支持断线重连复用同一考试记录 |
| `GradingService.PreviewGrades` | 统计待评测数、未解决 `SYSTEM_ERROR` 与当前聚合得分 | UC-08、BR-13 | 为教师发布成绩前提供阻塞项排查依据 |
| `GradingService.PublishGrades` | 锁考试行，确认无待评测且无 `SYSTEM_ERROR`，补建缺考 0 分记录，按单题全有或全无聚合总分并置 `CLOSED` | S05、BR-09/10/13/14/15 | 防止带系统故障强行发布或发布瞬间并发新增提交（§5.4） |
| `GradingService.GetMyGrade` | 仅在 `CLOSED` 后返回本人分题得分与总分 | UC-09、§6.1 | 考试结束前与发布前不泄露成绩排行或明细 |

### 6.4 `internal/exam/handler.go` & `internal/exam/mysql/repository.go`

- `ExamHandler`：实现 `/teacher/papers...`、`/teacher/exams...`、`/exams...` 及成绩查询发布全部 REST 接口（§6.1）。
- `mysql.Repository`：通过 `JOIN judge_attempt ja ON ja.id = s.active_attempt_id` 仅统计有效终态 `AC` 结果，确保重复提交或过期尝试不叠加得分（BR-06、BR-15）。

---

## 7. 提交、准入与 Outbox 模块（`internal/submission`）

### 7.1 `internal/submission/model.go`

- `Submission`、`SubmitCommand`、`SubmitResult`、`OutboxEvent`、`SubmissionView`、`CaseResultView`。
- `ComputeRequestHash(cmd)` 与 `ComputeSourceHash(sourceCode)`：保留源码原始空白计算 SHA-256（§4.8.1、§5.3.11）。
- `Submission.Activate(attemptID)` 与 `Submission.Finish(attemptID, verdict, dbNow)`：领域状态迁移方法（D02）。
- `SubmissionPolicy.Validate(cmd, authCtx, dbNow)`：纯决策函数，严格对应 §8.2 基本路径法 7 个二分支节点（D1–D7，圈复杂度 `V(G)=8`），依次判定参数合法性、资源权限、考试名单与时间窗口、单用户配额（`< 3`）、最短间隔（`>= 2s`）与全局容量上限（`< max_pending`）。

### 7.2 `internal/submission/repository.go`

- `SubmissionContextResolver`（`ResolveForSubmit`, `EnsureExamRecord`）：在事务内解析练习或考试固定版本与环境快照。
- `SubmissionRepository`（`FindByUserAndKey`, `LockUserAndGuardForSubmit`, `SaveWithAttemptAndOutbox`, `FindViewDetail`, `ListViews`）：封装幂等查询、固定锁序配额检查以及 `submission + judge_attempt + outbox_event` 单事务原子写入（D02、S01）。
- `OutboxRepository`（`ClaimPendingBatch`, `MarkSent`, `RescheduleOnError`）：支持多投递器实例基于短租约并发抢占而不重复发漏（§4.2、§4.8.2）。

### 7.3 `internal/submission/service.go`

| 服务与方法 | 含义 | 严格参考 | 设计理由 |
| :--- | :--- | :--- | :--- |
| `SubmissionService.Submit` | 先查幂等 -> 短事务锁 `user -> system_guard -> exam -> problem_version` -> 复查幂等 -> 校验并原子落库 | UC-04、A01、S01、§4.8.1 | 彻底解决数据库写入与 MQ 发布双写一致性问题，保证同键同载荷幂等返回同一 `submissionId`、同键异载荷返回 `409` |
| `SubmissionService.EnqueueValidation` | 实现 `problem.ValidationEnqueuer`，使用相同 `system_guard` 守卫写入 `VALIDATION` 提交 | §5.3.4、§5.3.16 | 防止教师并发触发大量校验绕过全局容量上限 |
| `AuthorizedQueryService.QuerySubmission` | 对象级权限校验（本人/所属教师/管理员）与反馈策略过滤 | UC-05、R04、S04、BR-07/08/12 | 考试中仅返回阶段与最终判定，练习中剔除隐藏测试点预览，无权统一返回 404 防止枚举 |
| `AuthorizedQueryService.ListSubmissions` | 分页返回本人提交历史（或教师所属考试过滤） | §6.1 | 禁止开放全站他人代码列表（BR-11） |
| `OutboxPublisher.Run` / `PublishOnce` | 1 秒周期扫描待投递事件，获 Broker Confirm 后标记 `SENT` | S01、§4.8.2 | 在事务外异步投递 MQ，避免网络抖动拖长数据库行锁 |

### 7.4 `internal/submission/handler.go` & `internal/submission/mysql/repository.go`

- `SubmissionHandler.Submit`：校验 `Idempotency-Key` UUID 请求头并返回 `202 Accepted` 与 `pollAfterMs: 2000`（§6.1）。
- `QueryHandler.List` / `Get`：提交列表与详情入口（§6.1）。
- `mysql.Repository`：按固定锁序锁定 `app_user`、`system_guard`、目标题目/考试并原子插入 `submission`、`judge_attempt`、`outbox_event`。

---

## 8. 评测协调与故障恢复模块（`internal/judge`）

### 8.1 `internal/judge/model.go` & `internal/judge/repository.go`

- `JudgeAttempt`、`CaseResult`：映射 `judge_attempt` 与 `case_result`（§5.3.12–5.3.13）。
- `(a *JudgeAttempt) Claim(...)` 与 `(a *JudgeAttempt) Expire(...)`：封装尝试状态迁移（D02、T02）。
- `HashLeaseToken(rawToken)`：服务端仅存储租约令牌 SHA-256 摘要（§4.8.3）。
- `JudgeRepository`：定义原子领取、租约续期、阶段更新、制品鉴权、加锁回报、基础设施故障重试调度、过期扫描与管理员恢复接口。

### 8.2 `internal/judge/service.go`

| 服务与方法 | 含义 | 严格参考 | 设计理由 |
| :--- | :--- | :--- | :--- |
| `JudgeCoordinator.Claim` | 条件更新 `CREATED -> LEASED` 并置 `submission=RUNNING`，返回一次性 `leaseToken` | S02、§4.8.3、§6.2 | 仅当 `attempt` 为 `active_attempt` 且处于 `CREATED` 时允许领取，防止重复消息导致双执行 |
| `JudgeCoordinator.Heartbeat` | 校验活跃租约与令牌哈希，延长 `lease_until` 至 `dbNow + 30s` | S02、§6.2 | 过期令牌无法复活，确保僵尸 Worker 失去写权限 |
| `JudgeCoordinator.UpdatePhase` | 校验有效租约后更新 `PREPARING/COMPILING/RUNNING/REPORTING` | §6.2 | 为前端轮询提供细粒度执行阶段反馈 |
| `JudgeCoordinator.OpenArtifact` | 校验租约与测试点归属后打开制品只读流 | §6.2 | 确保 Worker 只能下载当前任务所属版本的数据，且不暴露主应用路径 |
| `JudgeCoordinator.Complete` | 锁 `submission -> attempt`，校验 `report_hash` 幂等性与租约 fencing，写入 `case_result` 并更新终态 | S02、§4.8.3、§6.2 | 同一报告重复投递返回 `duplicate`，旧 Worker 迟到回报返回 `stale` 而不覆盖新尝试结果 |
| `JudgeCoordinator.ReportInfraFailure` | 标记 `INFRA_FAILED`，未超 2 次预算则进 `RETRY_WAIT`（5s/15s 退避），耗尽则置 `FAILED/SYSTEM_ERROR` | §4.8.4、§6.2 | 基础设施故障不计入学生 WA/RE，保障成绩公平（BR-09） |
| `RecoveryService.RecoverExpiredAttempts` | 每 5 秒扫描过期 `LEASED` 尝试与到期 `RETRY_WAIT` 提交，创建新 `attempt` 与 `outbox_event` | A03、NFR-04、D02 | Worker 崩溃后 30s 租约到期 + 5s 扫描即可自动恢复（IT-06） |
| `RecoveryService.RepublishStaleQueuedAttempts` | 对 `CREATED` 超 30 秒未领取的 `active_attempt` 补发同 ID 通知 | §4.8.2、A03、IT-09 | 修复 MQ 丢失通知导致的饥饿，且不凭空增加重试次数 |
| `RecoveryService.AdminListTasks` / `AdminRecoverSubmission` | 管理员分页排查任务及幂等恢复 `FAILED` 提交（拒绝已 `CLOSED` 考试，写审计） | UC-11、S06、§6.1 | 控制人工恢复权限与边界，保证操作可审计 |

### 8.3 `internal/judge/handler.go` & `internal/judge/mysql/repository.go`

- `InternalJudgeHandler`：实现 `/internal/v1/attempts/...` 全部 6 个内部接口，并通过 `WorkerAuthMiddleware` 校验独立服务凭据（§6.2）。
- `AdminJudgeHandler`：实现 `/admin/judge/tasks` 与 `/admin/submissions/{id}/recover`（§6.1）。
- `mysql.Repository`：通过 `submission -> judge_attempt` 固定锁序与 `WHERE ... FOR UPDATE` 保证回报与恢复并发互斥（IT-10）。

---

## 9. 独立评测执行器与组装层（`internal/worker`、`internal/bootstrap`、`cmd/`）

### 9.1 `internal/worker/client.go`

- `JudgeClient` 接口与 `HTTPJudgeClient` 实现：封装 `Claim`、`Heartbeat`、`UpdatePhase`、`DownloadArtifact`、`ReportResult`、`ReportInfraFailure`（§4.7、§6.2）。
- **设计理由与当前部署说明**：强制 Worker 通过独立内部端口（`:8081`）与 Service Token 访问主应用，物理上不持有主库连接或业务凭据（N01）。当前 Docker Compose 与本地联调环境中，内网通信使用明文 HTTP（如 `http://api:8081`，依赖隔离的容器内网与独立端口）；生产环境如需跨主机传输，应前置 mTLS/HTTPS 代理或内网 TLS 终止。

### 9.2 `internal/worker/sandbox.go`

- `SandboxAdapter`（`Compile`, `Run`, `Terminate`）：多语言（`CPP17`/`C11`/`PY3`/`JAVA17`）编译与执行适配器接口及 `IsolateSandboxAdapter` 实现（D02、ADR-04、§4.8.5）。
  - **隔离模式现状与已知限制**：默认 `SANDBOX_MODE=process` 使用独立进程组（`Setpgid`）与墙钟/CPU/内存/输出监测；`SANDBOX_MODE=isolate` 已实现 Linux `isolate --cg` 调用与元数据解析代码路径（仅针对 C/C++），但当前 `deploy/Dockerfile.worker` 镜像未安装 `isolate` 且以非 root 用户 `ojworker` 运行，因此现行容器镜像无法启用 `isolate`，`PY3` 与 `JAVA17` 亦会强制回退至 `process` 模式。
- `OutputChecker`（`Compare`）与 `DefaultOutputChecker`：在可信 Worker 进程中执行 `EXACT`（CRLF->LF 逐字节）与 `TOKENS`（ASCII 空白分词）比对（§4.8.4、§4.8.5）。
  - **已知安全限制（期望输出位置）**：当前 `JudgeOrchestrator` 将下载的 `.in` 与 `.out` 期望答案统一存放在 `workDir/cases`，与各测试点的运行目录 `workDir/run-*` 相邻。在默认的 `process` 模式下，用户进程与 Worker 处于同一 UID 且无文件系统隔离，因此用户程序理论上可通过相对路径（如 `../cases/*.out`）读取期望答案；生产加固需启用独立 UID/chroot 或完整 `isolate` 沙箱并将期望答案移至用户不可访问目录。

### 9.3 `internal/worker/orchestrator.go`

- `JudgeOrchestrator.Judge(parentCtx, task)`：严格实现 A02 活动图流程：90 秒 watchdog 上下文 -> `Claim` -> 独立 5 秒心跳 goroutine（失败立即 `cancel()`）-> 下载并校验测试点 SHA-256 -> 编译 -> 按 `ordinal` 顺序逐点执行（首个非 `AC` 立即终止）-> 按 `基础设施错误 > MLE > OLE > TLE > RE > 输出比较` 优先级判定 -> 上报结果 -> `defer` 清理临时目录与进程树（A02、S02、§4.8.4–4.8.5）。

### 9.4 `internal/worker/consumer.go`

- `QueueConsumer`（`NewQueueConsumer`, `Run`）：使用带缓冲 channel 控制执行槽位（通过环境变量 `WORKER_SLOTS` 配置，默认容量为 2），获取空闲槽位后再从 RabbitMQ 领取并派发 `JudgeOrchestrator.Judge`，停机时等待活跃槽位安全退出（P01、§4.2、§4.8.6、§9.2）。

### 9.5 `internal/bootstrap/` 与 `cmd/`

- `internal/bootstrap/config.go`：`APIConfig`、`WorkerConfig`、`LoadAPIConfig()`、`LoadWorkerConfig()`，敏感凭据与运行参数全部从环境变量注入（§9.1）。
- `internal/bootstrap/app.go`：`RunAPI`、`RunAPIWithPublisher`、`RunWorker`、`RunWorkerWithConsumer`，完成显式依赖组装、公开/内部双 Gin 服务路由注册、Outbox 与 Recovery 后台监督循环启动，以及基于有界 context 的优雅停机（§4.2、§9.2）。
- 4 个命令入口：
  - `cmd/api/main.go`：独立主应用服务入口，监听公开端口（`:8080`）与内部端口（`:8081`），捕获 `SIGINT`/`SIGTERM` 驱动平滑退出（§7.5、§9.1–9.2）。
  - `cmd/worker/main.go`：独立评测执行器入口，通过内部 HTTP 与 RabbitMQ 消费执行任务。
  - `cmd/server/main.go`：一体化联调入口，支持 `EMBED_WORKER=true` 在同进程内同时运行 API 与 Worker，并在 `RABBITMQ_URL` 为空或 `memory://` 时使用内存队列简化单机联调。
  - `cmd/seed/main.go`：幂等演示数据初始化 CLI，用于创建演示账户、自编题目（含制品文件）、封存试卷与演示考试（§9.1）。
