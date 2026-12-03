# `internal/judge` 与 `internal/worker` 模块实现报告

## 1. 模块总体架构与核心机制

`internal/judge`（控制面）与 `internal/worker`（执行面）共同实现异步隔离评测、租约 fencing、故障自动恢复与管理员人工干预：

1. **租约 Fencing 与令牌哈希校验**：Worker 调用 `Claim` 时，服务端生成 32 字节随机 `leaseToken`，仅将明文返回给领取者，数据库仅存 `HashLeaseToken` 计算出的 SHA-256 摘要。后续心跳、阶段上报、制品下载与结果回报均需校验 `active_attempt_id`、`LEASED` 状态、令牌哈希与 `lease_until > dbNow`，彻底拦截过期僵尸 Worker 覆盖新结果（§4.8.3）。
2. **退避重试与预算控制**：`ReportInfraFailure` 与租约过期恢复按 5 秒、15 秒退避调度，最多自动重试 2 次（`RETRY_WAIT`）；耗尽后收敛为 `FAILED` / `SYSTEM_ERROR`，防止基础设施故障被误判为学生 WA/RE（BR-09）。
3. **90 秒 Watchdog 与 5 秒心跳取消传播**：`JudgeOrchestrator.Judge` 创建 90 秒超时上下文并启动每 5 秒发送心跳的监督 goroutine；一旦心跳失败立即 `cancel()` 中断编译与沙箱运行，`defer` 统一清理临时目录与进程树（A02、§4.8.5）。
4. **有界槽位并发控制**：`QueueConsumer` 通过带缓冲通道信号量（可通过 `WORKER_SLOTS` 配置，默认容量为 2）在消费前获取空闲槽位，防止并发过载导致计时失真（§4.8.6）。

---

## 2. 时序与故障恢复状态可视化

```mermaid
sequenceDiagram
    autonumber
    participant MQ as RabbitMQ
    participant C as QueueConsumer
    participant O as JudgeOrchestrator
    participant S as SandboxAdapter
    participant H as InternalJudgeHandler
    participant JC as JudgeCoordinator
    participant DB as MySQL

    MQ->>C: OutboxMessage (attemptId)
    C->>C: 获取空闲槽位 (cap=WORKER_SLOTS, 默认 2)
    C->>O: Judge(ctx, msg)
    O->>H: POST /internal/v1/attempts/{id}/claim
    H->>JC: Claim(ctx, attemptID, workerID)
    JC->>DB: 锁定 submission -> judge_attempt, 置 LEASED, 写 tokenHash 与 dbNow+30s
    JC-->>O: ClaimResponse (leaseToken, testCases)

    par 5秒心跳协程
        loop 每 5s
            O->>H: POST /heartbeat (leaseToken)
            H->>JC: Heartbeat -> 续约 dbNow+30s
            alt 租约失效
                JC-->>O: ErrStaleLease
                O->>O: cancel() 立即中断评测
            end
        end
    and 90秒 Watchdog 执行流
        O->>H: GET /artifacts/{caseId}/{kind} + SHA-256 校验
        O->>S: Compile (隔离编译)
        loop 按 ordinal 升序执行 (Fail-Fast)
            O->>S: Run(binary, input, limits)
            O->>O: DefaultOutputChecker.Compare (EXACT / TOKENS)
        end
    end

    O->>H: POST /result (leaseToken, reportHash, caseResults)
    H->>JC: Complete -> 锁 submission -> attempt
    alt report_hash 已提交
        JC-->>O: status = duplicate
    else 租约失效或非 active_attempt
        JC-->>O: status = stale (Fencing 拦截)
    else 校验通过
        JC->>DB: 写 case_result, 更新 SUCCEEDED / FINISHED
        JC-->>O: status = accepted
    end
```

```mermaid
stateDiagram-v2
    [*] --> CREATED: 提交创建首个 attempt
    CREATED --> LEASED: JudgeCoordinator.Claim (dbNow+30s)
    CREATED --> CREATED: RecoveryService 对超 30s 未领取补发同 ID 通知

    LEASED --> LEASED: Heartbeat 续约 (dbNow+30s)
    LEASED --> SUCCEEDED: Complete 校验通过 (accepted)
    LEASED --> EXPIRED: RecoveryService 5s 扫描发现租约过期
    LEASED --> INFRA_FAILED: ReportInfraFailure 上报基础设施故障

    EXPIRED --> RETRY_WAIT: 重试次数 < 2 (退避 5s / 15s)
    INFRA_FAILED --> RETRY_WAIT: 重试次数 < 2 (退避 5s / 15s)
    EXPIRED --> SYSTEM_ERROR: 重试预算耗尽 (submission=FAILED)
    INFRA_FAILED --> SYSTEM_ERROR: 重试预算耗尽 (submission=FAILED)

    RETRY_WAIT --> CREATED: 到达 retry_at 后新建 attempt 与 outbox
    SYSTEM_ERROR --> CREATED: AdminRecoverSubmission 人工恢复并写审计
    SUCCEEDED --> [*]
```

---

## 3. 逐文件与逐函数实现说明

- **`internal/judge/model.go` & `repository.go`**：`JudgeAttempt.Claim`/`Expire` 封装状态机迁移；`HashLeaseToken` 计算 SHA-256 摘要；`JudgeRepository` 定义控制面持久化契约。
- **`internal/judge/service.go` & `handler.go` & `mysql/repository.go`**：
  - `JudgeCoordinator` 实现 `Claim`、`Heartbeat`、`UpdatePhase`、`OpenArtifact`、`Complete`（`submission -> attempt` 锁序 + `report_hash` 幂等 + fencing）与 `ReportInfraFailure`。
  - `RecoveryService` 每 5 秒执行 `RecoverExpiredAttempts`（A03）与 `RepublishStaleQueuedAttempts`，并提供 `AdminListTasks` 与 `AdminRecoverSubmission`（拒绝已 `CLOSED` 考试，写 `audit_log`）。
  - `InternalJudgeHandler` 与 `AdminJudgeHandler` 暴露 `/internal/v1/attempts/...`（由 `WorkerAuthMiddleware` 校验独立服务凭据）与 `/api/v1/admin/...`。
- **`internal/worker/`**：
  - `client.go`：`JudgeClient` 与 `HTTPJudgeClient` 通过 Bearer Service Token 与 `X-Lease-Token` 与主应用通信。
  - `sandbox.go`：`SandboxAdapter`、`OutputChecker`、`DefaultOutputChecker.Compare`（`EXACT` CRLF->LF 逐字节、`TOKENS` ASCII 分词）与 `IsolateSandboxAdapter`。
  - `orchestrator.go`：`JudgeOrchestrator.Judge` 编排 90s watchdog、5s 心跳、SHA-256 校验、隔离编译、逐点 fail-fast 与 `classifyRunVerdict`（`MLE > OLE > TLE > RE > AC`）。
  - `consumer.go`：`QueueConsumer.Run` 管理可配置槽位数（`WORKER_SLOTS`，默认 2）的并发消费与优雅退出。
