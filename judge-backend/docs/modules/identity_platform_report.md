# `internal/identity` 与 `internal/platform` 模块实现报告

## 1. 模块定位与整体架构

`judge-backend` 的基础设施层（`internal/platform`）与身份鉴权层（`internal/identity`）共同承担系统的数据访问、消息队列通信、对象/产物存储、结构化日志与审计，以及用户认证、会话管理、CSRF 防护与 RBAC 权限控制职责：

- **`internal/platform`**：提供与业务域解耦的基础能力，包括 MySQL 连接池与 `READ COMMITTED` 事务封装（`mysql`）、RabbitMQ 发布/订阅重连客户端（`rabbitmq`）、基于本地文件系统的限流临时写入与 SHA-256 内容寻址存储（`artifact`），以及携带 `requestId`/`submissionId`/`attemptId` 的日志与只增安全审计仓储（`logging`）。
- **`internal/identity`**：构建于 `platform` 之上，完成用户名归一化、bcrypt 口令编码、`crypto/rand` 会话签发与 SHA-256 哈希落库、HMAC-SHA256 派生 CSRF 令牌、HTTP 认证/CSRF/角色中间件，以及停用账户时的事务级全量会话吊销与审计留痕。

---

## 2. 核心流程可视化

### 2.1 登录与 CSRF 鉴权流程（`flowchart TD`）

```mermaid
flowchart TD
    A[客户端发起 POST /api/v1/auth/login] --> B[NormalizeUsername 归一化用户名]
    B --> C[UserRepository.FindByUsername 查询用户]
    C --> D{用户存在且 User.IsActive?}
    D -- 否 --> E[返回 401 Unauthorized 并由 RespondError 统一输出]
    D -- 是 --> F[BcryptEncoder.Verify 校验口令]
    F -- 失败 --> E
    F -- 成功 --> G[crypto/rand 生成 32B 原始会话令牌]
    G --> H[HashSessionToken 计算 SHA-256 摘要存入 web_session]
    H --> I[DeriveCSRFToken 基于 tokenHash 与 HMAC-SHA256 派生 CSRF 令牌]
    I --> J[设置 HttpOnly SameSite=Lax Cookie 并下发 CSRF 令牌]

    K[客户端发起写请求 POST/PUT/PATCH/DELETE] --> L[AuthMiddleware 提取 oj_session Cookie]
    L --> M[IdentityService.Authenticate 联表校验会话与账户状态]
    M --> N{Session.IsValid 且 User.IsActive?}
    N -- 否 --> O[返回 401 Unauthorized]
    N -- 是 --> P[将 AuthPrincipal 注入 Gin Context]
    P --> Q[CSRFMiddleware 检查 HTTP 方法]
    Q -- GET/HEAD/OPTIONS --> R[RequireRoles 校验角色并进入业务 Handler]
    Q -- 写方法 --> S[读取 X-CSRF-Token 请求头]
    S --> T{VerifyCSRFToken hmac.Equal 校验通过?}
    T -- 否 --> U[返回 403 CSRF_INVALID]
    T -- 是 --> R
```

### 2.2 停用账户并同事务撤销全量会话序列图（`sequenceDiagram`）

```mermaid
sequenceDiagram
    autonumber
    actor Admin as 管理员
    participant Handler as AdminUserHandler
    participant Service as IdentityService
    participant MySQL as platform/mysql.WithTx
    participant UserRepo as UserRepository
    participant SessRepo as SessionRepository
    participant AuditRepo as AuditRepository

    Admin->>Handler: PATCH /api/v1/admin/users/{id}/status (status=DISABLED)
    Handler->>Handler: AuthMiddleware -> CSRFMiddleware -> RequireRoles(ADMIN)
    Handler->>Service: UpdateUserStatus(ctx, actor, targetUserID, DISABLED)
    Service->>MySQL: WithTx(ctx, db, fn) [READ COMMITTED]
    MySQL->>MySQL: db.BeginTxx(ctx, LevelReadCommitted)
    Service->>MySQL: NowUTC(ctx, tx)
    Service->>UserRepo: UpdateStatus(ctx, tx, targetUserID, DISABLED)
    UserRepo-->>Service: 更新 app_user.status 成功
    Service->>SessRepo: RevokeAllByUserID(ctx, tx, targetUserID, dbNow)
    SessRepo-->>Service: 置位全部有效 web_session.revoked_at = dbNow
    Service->>AuditRepo: Record(ctx, tx, AuditEntry{USER_STATUS_UPDATED})
    AuditRepo-->>Service: 写入 audit_log 成功
    MySQL-->>Service: tx.Commit()
    Service-->>Handler: nil
    Handler-->>Admin: 204 No Content
```

---

## 3. `internal/platform` 逐文件实现与原理说明

### 3.1 `internal/platform/mysql/db.go`
- **`NewDB(ctx, cfg)`**：初始化 `sqlx.DB` 连接池，配置 `MaxOpenConns`、`MaxIdleConns`、`ConnMaxLifetime`，并执行 `SET SESSION TRANSACTION ISOLATION LEVEL READ COMMITTED`，避免 `REPEATABLE READ` 下的间隙锁放大与快照陈旧。
- **`WithTx(ctx, db, fn)`**：显式开启 `sql.LevelReadCommitted` 事务，使用 `defer` 捕获 `panic` 与业务 `error` 自动回滚，仅在 `fn` 返回 `nil` 时 `Commit()`。
- **`NowUTC(ctx, ext)`**：查询 `SELECT UTC_TIMESTAMP(3)` 获取数据库毫秒级 UTC 时间，杜绝应用节点时钟漂移对考试窗口与租约判断的影响（BR-01）。

### 3.2 `internal/platform/rabbitmq/mq.go`
- **`Publisher` / `Consumer`**：定义窄接口解耦 Outbox 投递器/Worker 与 AMQP 驱动。
- **`Client.Publish`**：声明持久化队列，发送 `amqp.Persistent` 消息并等待 Broker `Publisher Confirm` 确认后才允许 Outbox 标记 `SENT`。
- **`Client.Consume`**：设置 `Qos(PrefetchCount=2)` 有界预取、手动 `Ack`/`Nack(requeue=true)`，并在断线后按指数退避（1s..30s）自动重连。

### 3.3 `internal/platform/artifact/store.go`
- **`LocalFSStore.PutTemp`**：通过 `io.LimitReader(r, maxBytes+1)` 与 `io.MultiWriter(f, sha256.New())` 在流式写入临时区的同时完成大小限制校验与 SHA-256 摘要计算。
- **`LocalFSStore.CommitFromTemp`**：按摘要前两位分目录构造内容寻址路径，通过 `os.Rename` 原子移入并 `Chmod(0o440)` 设为只读对象，命中重复哈希时自动去重。
- **`LocalFSStore.Open` / `CleanupOrphanTemp`**：校验路径防穿越后打开只读流，或清理超过保留期的孤立临时文件。

### 3.4 `internal/platform/logging/logger.go`
- **`NewLogger` / `WithRequestID` / `WithTraceIDs` / `FromContext`**：基于 `log/slog` 输出 JSON 结构化日志，将 `requestId`、`submissionId`、`attemptId` 注入上下文实现全链路串联（NFR-09），严禁输出凭据或源码。
- **`AuditRepository` / `MySQLAuditRepository`**：仅提供只增 `Record` 方法写入 `audit_log`，不提供更新或删除接口。

---

## 4. `internal/identity` 逐文件实现与原理说明

- **`model.go`**：`NormalizeUsername` 对登录名执行 `TrimSpace` + `ToLower` 保证归一化唯一；`User.IsActive()` 与 `Session.IsValid(dbNow)` 封装领域层状态校验。
- **`repository.go`**：定义 `UserRepository`、`SessionRepository`、`PasswordEncoder` 窄接口与 `BcryptEncoder` 实现。
- **`service.go`**：`Login` 校验账户与 bcrypt 密码后用 `crypto/rand` 生成 32 字节令牌、存 `SHA-256` 摘要并派生 CSRF Token；`Authenticate` 基于 DB UTC 时间实时校验会话与账户有效性；`CreateUser` 与 `UpdateUserStatus` 在事务内完成写操作、`RevokeAllByUserID` 及 `audit_log` 记录；`DeriveCSRFToken`/`VerifyCSRFToken` 使用 `hmac.Equal` 常量时间比对防范时序侧信道。
- **`handler.go` & `mysql/repository.go`**：`AuthHandler` 管理 `HttpOnly` Cookie 与 `AuthMiddleware`/`CSRFMiddleware`/`RequireRoles` 中间件；`AdminUserHandler` 暴露管理员建号与停用入口；`RespondError` 统一映射业务错误为 REST JSON。
