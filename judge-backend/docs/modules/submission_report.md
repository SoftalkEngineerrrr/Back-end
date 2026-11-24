# `internal/submission` 模块实现报告

## 1. 模块职责与总体架构

`internal/submission` 模块负责在线评测后端从代码提交准入、幂等去重、事务落库、可靠异步投递到结果授权查询的全生命周期管理。领域模型与纯决策策略内聚于 `model.go`，存储与锁契约定义于 `repository.go`，业务编排与异步投递循环实现于 `service.go`，HTTP 协议适配位于 `handler.go`，基于事务与行级锁的持久化细节由 `mysql/repository.go` 承担。

---

## 2. 核心设计机制

1. **两阶段幂等校验**：请求进入 `SubmissionService.Submit` 后先执行事务前快路径查询 `FindByUserAndKey`；命中且 `RequestHash` 一致直接返回原 `submissionId`，冲突返回 `409 Conflict`。未命中则在短事务锁定配额后再次复查幂等记录，防止并发请求穿透产生重复提交（A01、S01）。
2. **固定锁序防死锁**：事务内严格遵循 `app_user -> system_guard -> exam -> problem_version` 的全序加锁顺序，消除并发提交与校验之间的循环等待死锁（§4.8.1）。
3. **考试与练习反馈策略过滤**：`AuthorizedQueryService` 先校验对象级权限（本人、所属考试教师或管理员，无权统一返回 404），再根据上下文过滤：考试提交对考生隐藏逐点明细与隐藏测试点数量（BR-12），练习提交剔除隐藏测试点的输出预览（BR-08）。
4. **事务 Outbox 可靠投递**：在同一数据库事务中原子插入 `submission`、`judge_attempt` 与 `outbox_event`，由独立后台循环 `OutboxPublisher` 以短租约抢占并在获得 RabbitMQ `Publisher Confirm` 后标记 `SENT`，彻底解决 DB 与 MQ 双写一致性问题（ADR-02、S01）。

---

## 3. `SubmissionPolicy` 基本路径与 Outbox 序列图

```mermaid
flowchart TD
    Start([开始 Validate]) --> D1{D1: 源码空或超 64KiB?}
    D1 -- True --> R422([返回 422 ErrValidation])
    D1 -- False --> D1b{语言为 CPP17?}
    D1b -- False --> R422
    D1b -- True --> D4{D4: 有题目访问权限?}
    D4 -- False --> R404([返回 404 ErrNotFound])
    D4 -- True --> D5{D5: 考试上下文?}
    D5 -- True --> D6a{在考生名单内?}
    D6a -- False --> R403([返回 403 ErrForbidden])
    D6a -- True --> D6b{处于考试有效窗口?}
    D6b -- False --> R409([返回 409 ErrExamNotActive])
    D6b -- True --> D7a{用户非终态 >= 3 或间隔 < 2s?}
    D5 -- False --> D7a
    D7a -- True --> R429U([返回 429 ErrRateLimited])
    D7a -- False --> D7b{全局非终态 >= max_pending?}
    D7b -- True --> R429G([返回 429 ErrCapacityExceeded])
    D7b -- False --> Pass([准入放行 nil])
```

```mermaid
sequenceDiagram
    autonumber
    participant Client as 客户端
    participant Handler as SubmissionHandler
    participant Service as SubmissionService
    participant MySQL as MySQLRepository
    participant Publisher as OutboxPublisher
    participant MQ as RabbitMQ (Confirm)

    Client->>Handler: POST /api/v1/submissions (Idempotency-Key)
    Handler->>Service: Submit(ctx, userID, cmd, key)
    Service->>MySQL: 事务前查询 FindByUserAndKey
    alt 命中且 RequestHash 一致
        MySQL-->>Service: 返回原提交
        Service-->>Handler: 202 Accepted (原 submissionId)
    else 命中但 RequestHash 冲突
        Service-->>Handler: 409 IDEMPOTENCY_CONFLICT
    else 未命中
        Service->>MySQL: BeginTx (READ COMMITTED)
        MySQL->>MySQL: LockUserAndGuardForSubmit (user -> system_guard)
        MySQL->>MySQL: 事务内复查 FindByUserAndKey
        MySQL->>MySQL: ResolveForSubmit (exam -> problem_version)
        Service->>Service: SubmissionPolicy.Validate(cmd, authCtx, dbNow)
        MySQL->>MySQL: SaveWithAttemptAndOutbox (同事务写三表 + 回填 active_attempt_id)
        MySQL-->>Service: Commit
        Service-->>Handler: 202 Accepted (新 submissionId)
    end

    loop 每 1s 后台扫描
        Publisher->>MySQL: ClaimPendingBatch (短租约 15s)
        Publisher->>MQ: Publish(OutboxMessage) + 等待 Publisher Confirm
        alt Confirm ACK
            Publisher->>MySQL: MarkSent
        else 失败或超时
            Publisher->>MySQL: RescheduleOnError (next_publish_at = dbNow + 5s)
        end
    end
```

---

## 4. 逐文件与逐函数实现说明

- **`model.go`**：`ComputeRequestHash` 保留源码原始空白符计算 SHA-256；`Submission.Activate`/`Finish` 封装状态迁移；`SubmissionPolicy.Validate` 实现纯函数准入决策。
- **`repository.go` & `mysql/repository.go`**：`LockUserAndGuardForSubmit` 锁定 `app_user` 与 `system_guard` 单行守卫；`ResolveForSubmit` 在事务中解析练习或考试上下文；`SaveWithAttemptAndOutbox` 在单事务中插入三表并回填 `active_attempt_id`。
- **`service.go` & `handler.go`**：`SubmissionService.Submit` 与 `EnqueueValidation` 共享同一容量守卫协议；`AuthorizedQueryService` 实现对象级授权与反馈裁剪；`OutboxPublisher` 实现异步可靠投递；`SubmissionHandler`/`QueryHandler` 完成参数校验与 202/200 响应。
