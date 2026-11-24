# `internal/problem` 题目管理模块实现报告

## 1. 模块概述与分层架构

`internal/problem` 模块负责在线评测系统中的题目全生命周期管理，涵盖题目创建、版本草稿编辑、测试点上传与内容寻址存储、参考程序自动化校验、题目发布及公开题库查询：

- **`model.go`**：定义 `Problem`、`ProblemVersion`、`TestCase` 核心领域实体，封装内容摘要计算函数 `ComputeContentHash` 与发布前静态校验函数 `ValidateDraftForPublish`。
- **`repository.go`**：声明仓储接口 `ProblemRepository`、`ProblemFilter` 与异步校验入队窄接口 `ValidationEnqueuer`，解耦 `problem` 与 `submission` 具体实现。
- **`service.go`**：实现 `ProblemService` 与 `ReferenceValidationService`，负责乐观锁版本更新、防越权查询过滤、`READY` 快照不可变性保障、测试点两阶段落盘及校验回调状态流转。
- **`handler.go`**：实现 `ProblemHandler`，处理 HTTP 请求参数解析、身份上下文提取与统一错误码映射。
- **`mysql/repository.go`**：基于 MySQL 事务实现 `ProblemRepository`，通过 `FOR UPDATE` 行锁与 `revision` 乐观锁条件更新保障并发安全。

---

## 2. 题目版本状态机与校验发布时序

```mermaid
stateDiagram-v2
    [*] --> DRAFT: CreateProblem / ForkVersion
    DRAFT --> DRAFT: UpdateDraftVersion (校验 revision 乐观锁)
    DRAFT --> DRAFT: UploadTestCase (锁父版本防竞态)
    DRAFT --> VALIDATING: ValidateVersion (静态校验 + content_hash + 入队)
    VALIDATING --> READY: OnValidationFinished (verdict == AC 且 content_hash 一致)
    VALIDATING --> DRAFT: OnValidationFinished (非 AC 或 content_hash 不一致)
    READY --> READY: PublishProblem (切换 current_version_id 并写 audit_log)
    READY --> DRAFT: ForkVersion (派生新版本，原 READY 不可变)
```

```mermaid
sequenceDiagram
    autonumber
    actor Teacher as 教师
    participant Handler as ProblemHandler
    participant ValSvc as ReferenceValidationService
    participant Repo as ProblemRepository
    participant Enq as ValidationEnqueuer
    participant Judge as JudgeCoordinator回调

    Teacher->>Handler: POST /api/v1/teacher/problem-versions/{id}/validate
    Handler->>ValSvc: ValidateVersion(ctx, teacher, versionID, lang, code)
    ValSvc->>Repo: LockVersionByID(ctx, tx, versionID)
    ValSvc->>Repo: ListTestCasesByVersion(ctx, tx, versionID)
    ValSvc->>ValSvc: ValidateDraftForPublish & ComputeContentHash
    ValSvc->>Enq: EnqueueValidation(ctx, tx, teacherID, versionID, lang, code, contentHash)
    Enq-->>ValSvc: validationSubmissionID
    ValSvc->>Repo: MarkVersionValidating(ctx, tx, versionID, contentHash, validationSubmissionID)
    ValSvc-->>Handler: 202 Accepted (VALIDATING)

    Note over Judge: Worker 隔离执行参考程序完成
    Judge->>ValSvc: OnValidationFinished(ctx, tx, versionID, expectedHash, verdict, dbNow)
    ValSvc->>Repo: LockVersionByID(ctx, tx, versionID)
    alt verdict == AC 且 content_hash 匹配
        ValSvc->>Repo: MarkVersionReady(ctx, tx, versionID, expectedHash, dbNow)
    else 非 AC 或摘要不一致
        ValSvc->>Repo: RevertVersionToDraft(ctx, tx, versionID)
    end
```

---

## 3. 逐文件与逐函数实现原理

### 3.1 `internal/problem/model.go`
- **`ComputeContentHash(v, cases)`**：拷贝测试点切片并按 `Ordinal` 升序排列以保证顺序无关性；随后将 `StatementMD`、`CheckerType`、四项资源限制（`TimeLimitMS`、`WallLimitMS`、`MemoryLimitKB`、`OutputLimitBytes`）及每个测试点的 `Ordinal`、`IsSample`、`InputHash`、`ExpectedHash` 规范化拼接并计算 SHA-256 摘要，作为版本冻结与防篡改依据（§5.3.4）。
- **`ValidateDraftForPublish(v, cases)`**：校验版本必须处于 `DRAFT` 状态、题面非空且不超过 256 KiB、资源限制在合法区间（CPU 100–3000ms、Wall `time_limit_ms`–5000ms、内存 64–256 MiB、输出 1 KiB–1 MiB）、测试点数量 1–10 且至少包含 1 个公开样例与 1 个隐藏测试点（UC-02、§5.3.4–5.3.5）。

### 3.2 `internal/problem/service.go`
- **`ProblemService.ListPublic`**：规范化分页参数（默认 20、最大 100），仅返回 `visibility=PUBLIC`、`status=ACTIVE` 且 `current_version_id` 非空的题目。
- **`ProblemService.GetPublic`**：对非所属教师的私有题、归档题或无已发布版本的题目统一返回 `ErrNotFound`（HTTP 404）防止探测；返回详情时严格过滤仅保留 `IsSample == true` 的样例，绝不暴露隐藏测试点路径或内容（BR-08）。
- **`ProblemService.CreateProblem` / `ForkVersion`**：新建题目默认 `PRIVATE` 并附带首个 `DRAFT` 版本；`ForkVersion` 锁定题目行后从已有版本复制新草稿，保障 `READY` 版本不可原位修改（BR-04）。
- **`ProblemService.UpdateDraftVersion`**：在事务中锁定版本行并校验 `v.Status == VersionDraft`，通过 `WHERE id = ? AND status = 'DRAFT' AND revision = ?` 乐观锁更新并递增 `revision`，防止并发覆盖。
- **`ProblemService.UploadTestCase`**：先调用 `artifacts.PutTemp` 限流写临时区并算哈希，再 `CommitFromTemp` 转入只读对象区，最后在事务中锁定父版本 `DRAFT` 行写入 `test_case`，消除与校验封存之间的并发竞态（IT-15）。
- **`ProblemService.PublishProblem`**：校验目标版本属本题目且为 `READY` 后更新 `current_version_id` 与可见性，并写入 `audit_log`。
- **`ReferenceValidationService.ValidateVersion` / `OnValidationFinished`**：复用主评测队列入队 `VALIDATION` 提交，回调时比对 `content_hash` 仅在 `AC` 且摘要一致时转 `READY`，否则退回 `DRAFT`。
