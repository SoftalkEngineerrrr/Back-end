# 「在线编程评测与考试平台」终态产品技术文档

> **源码基线**: Round 2（Wave 0–2）全量修复与双独立复审验收后终态（**164 个文件 / 37,131 行**，其中后端 `83` 文件 `20,498` 行，前端 `81` 文件 `16,633` 行）  
> **测试与构建基线**: `go vet` 0 告警 · `go test -race` 12/12 包全绿（覆盖率 `27.9%`）· `vitest` 10/10 文件 `37/37` 用例全绿 · `tsc`/`eslint`/`vite build` 0 报错 0 警告  
> **关联审计基线**: 参见 [审计总报告门户](../audit/README.md) 与 [Round 2 变更验收报告](../audit/07_Wave0-2修复与变更验收报告.md)

---

## 1. 产品定位与三端能力矩阵

本平台是一套面向高校课程教学与严肃在线编程考试的全栈在线评测系统（`SEOJ`），支持 **C11 / C++17 / Python 3 / Java 17** 四种语言，具备强隔离沙箱评测、题目不可变版本管理、考试闭卷防泄密、人工故障恢复与全流程审计能力。

| 角色视点 | 核心业务能力 | 关键安全与可靠性护栏 |
| :--- | :--- | :--- |
| **学生 / 考生 (`STUDENT`)** | 公开题库浏览与练习提交、实时评测轮询、在线考试入场与单调时钟防篡改倒计时、草稿防丢自动保存、考后个人成绩与明细查询 | 考试模式 `VERDICT_ONLY` 屏蔽测试点明细/总数与内部 `workerId`；仅 `RUNNING` 窗口允许入场与提交；401 自动原子清会话防死循环；禁止读取他人或 `DRAFT` 考试 |
| **教师 (`TEACHER`)** | 题目创建与 `DRAFT → VALIDATING → READY` 版本生命周期、测试点内容寻址上传与标程校验、试卷组卷与封存（`SEALED`）、考试创建/名单设置/发布预检/取消、考后成绩汇总与一键发布 | `UpdatePaperItems`/`PublishExam` 校验跨教师私有题目归属与总分 `<= 10000`；标程隔离存储于 `userId+versionId` `sessionStorage`；`READY` 版本与 `SEALED` 试卷严格不可变 |
| **管理员 (`ADMIN`)** | 用户创建与启停（即时撤销会话）、全局评测任务监控、对 `FAILED` 提交带 `Idempotency-Key` 人工恢复重试、只增审计日志查询 | 禁止停用自身账户防单点锁死；人工恢复拦截 `VALIDATION`、`CLOSED` 考试与非 `FAILED` 状态，受 `system_guard` 全局上限保护 |

---

## 2. 全栈系统架构与核心业务时序

### 2.1 全栈部署与三网隔离架构图

```mermaid
flowchart LR
    Client["浏览器（学生 / 教师 / 管理员）"] -->|"HTTP :80（安全头 / 登录与提交限流 / 禁 /internal/）"| Nginx["Nginx 1.27 Alpine (edge)"]
    Nginx -->|"proxy_pass /api/v1/*"| PublicAPI["Go Public API (:8080)"]
    Nginx -->|"静态资源"| SPA["Vue 3 + TypeScript SPA"]

    subgraph APINode["API 容器（edge + backend_net + judge_net, cap_drop ALL）"]
        PublicAPI --> MW["UUID Request-ID → 4MiB BodyLimit → Session/CSRF 鉴权"]
        MW --> Domain["Identity / Problem / Exam / Submission / Judge"]
        BgLoops["OutboxPublisher (1s) / RecoveryService (5s) / 孤儿临时文件清理 (10m)"]
        InternalAPI["Go Internal API (:8081)"] --> WorkerAuth["Bearer Token 鉴权"]
    end

    Domain -->|"READ-COMMITTED + UTC + 单表显式锁序"| MySQL[("MySQL 8.4 (backend_net internal)")]
    Domain -->|"SHA-256 内容寻址 tmp->objects"| Artifacts[("LocalFSStore /var/lib/oj/artifacts")]
    BgLoops -->|"Outbox JUDGE_REQUESTED"| RabbitMQ["RabbitMQ 3.13 (backend_net + judge_net)"]

    subgraph WorkerNode["Worker 容器（仅 judge_net internal, read_only, 非 root）"]
        Consumer["QueueConsumer（槽位完成后置 Ack/Nack）"] -->|"AMQP 消费"| RabbitMQ
        Consumer -->|"Claim / Heartbeat / Artifacts / Result"| InternalAPI
        Consumer -->|"4 语言编译+运行全入 isolate --cg"| Sandbox["Isolate Sandbox (UID 60000-60999)"]
    end
```

### 2.2 端到端异步评测与隔离执行时序图

```mermaid
sequenceDiagram
    participant FE as "前端 useSubmission"
    participant API as "Public API (:8080)"
    participant DB as "MySQL (Outbox)"
    participant MQ as "RabbitMQ"
    participant WK as "Worker + Isolate"
    participant IAPI as "Internal API (:8081)"

    FE->>API: POST /api/v1/submissions (Idempotency-Key)
    API->>DB: 单事务锁序校验 → 写 submission + judge_attempt + outbox_event
    API-->>FE: 202 Accepted (submissionId)
    Note over DB,MQ: OutboxPublisher 1s 轮询批量投递并 Confirm 确认
    DB->>MQ: Publish(attemptId)
    MQ->>WK: Deliver(attemptId)
    WK->>IAPI: POST /internal/v1/attempts/{id}/claim
    IAPI-->>WK: 200 Claimed (leaseToken, testCases, limits)
    WK->>WK: 先 isolate --cg 编译（无测试点文件）
    loop 逐测试点隔离运行（运行期零 .out 暴露）
        WK->>IAPI: GET /artifacts/{caseId}/input
        WK->>WK: isolate --cg 运行 + O_NOFOLLOW 读取 stdout.out
        WK->>IAPI: 运行完成后按需 GET /artifacts/{caseId}/output（ASCII 比对）
    end
    WK->>IAPI: POST /internal/v1/attempts/{id}/result (leaseToken + reportHash)
    IAPI->>DB: 校验 Fencing + 测试点归属 + 非样例预览置空 → 落库终态
    WK->>MQ: Ack(false)（失败则按 404/409 丢弃或 5xx 退避 Nack）
    FE->>API: usePolling (2s→5s, inFlightGen 守卫) 轮询终态结果
```

---

## 3. 部署与运维速查

| 场景 | 执行命令 | 说明 |
| :--- | :--- | :--- |
| **本地开发基础设施** | `cd 实验/Back-end && cp deploy/.env.example deploy/.env && make infra-up` | 仅在 `127.0.0.1` 暴露 MySQL (`3306`) 与 RabbitMQ (`5672/15672`) |
| **后端全量单测与构建** | `cd 实验/Back-end/judge-backend && go test -race ./... && go vet ./...` | 12/12 含测试包竞态检查；`make build` 构建 4 个二进制入口 |
| **前端开发、测试与构建** | `cd 实验/Front-end/judge-front && npm run test -- --run && npm run typecheck && npm run lint && npm run build` | `vitest` 37 用例 + `vue-tsc` + `eslint` + `vite build`（含 Monaco 分包） |
| **生产 Compose 校验与启动** | `docker compose --env-file deploy/.env -f deploy/docker-compose.yml config` | 强制校验必填环境变量，启用三网隔离、`api` 健康检查与 `nginx` 代理 |

---

## 4. 全仓技术文档导航（164 / 164 文件 100% 覆盖）

| 文档模块 | 文件路径 | 覆盖源码范围 | 规模（文件 / 行数） |
| :--- | :--- | :--- | :---: |
| **文档规范** | [00_文档规范与维护指南.md](./00_文档规范与维护指南.md) | 命名规范、统一术语表、文件卡片模板与增量维护流程 | — |
| **契约与数据全景** | [01_API契约与数据模型全景.md](./01_API契约与数据模型全景.md) | OpenAPI 48 端点 ↔ Go Handler ↔ FE Client ↔ MySQL 16 表与全仓锁序 | — |
| **后端技术细节 01** | [01_基础设施认证与部署.md](./02_后端技术细节/01_基础设施认证与部署.md) | `Makefile`、CI、`deploy/*`、`cmd/*`、`bootstrap`、`httpx`、`protocol`、`platform/*`、`identity`、`migrations` | **39 文件 / 4,838 行** |
| **后端技术细节 02** | [02_题库试卷与考试评分引擎.md](./02_后端技术细节/02_题库试卷与考试评分引擎.md) | `contracts/openapi.yaml`、`internal/problem/*`、`internal/exam/*` | **18 文件 / 7,324 行** |
| **后端技术细节 03** | [03_提交判题队列与沙箱执行器.md](./02_后端技术细节/03_提交判题队列与沙箱执行器.md) | `internal/submission/*`、`internal/judge/*`、`platform/rabbitmq/*`、`internal/worker/*`、`tests/integration/*` | **26 文件 / 8,336 行** |
| **前端技术细节 01** | [01_工程配置状态与核心引擎.md](./03_前端技术细节/01_工程配置状态与核心引擎.md) | 工程配置、`main/App`、`api/{client,http,types}`、`composables/*`、`router`、`stores/*`、`utils/*`、`styles` | **35 文件 / 4,948 行** |
| **前端技术细节 02** | [02_组件体系与Mock判题引擎.md](./03_前端技术细节/02_组件体系与Mock判题引擎.md) | `src/components/**/*`（17 文件）与 `src/api/mock/*`（9 文件） | **26 文件 / 5,942 行** |
| **前端技术细节 03** | [03_三端页面视图与交互流.md](./03_前端技术细节/03_三端页面视图与交互流.md) | `src/views/*.vue`（11 文件）、`views/teacher/*.vue`（7 文件）、`views/admin/*.vue`（2 文件） | **20 文件 / 5,743 行** |
| **合计** | — | **全仓前后端 100% 文件覆盖** | **164 文件 / 37,131 行** |
