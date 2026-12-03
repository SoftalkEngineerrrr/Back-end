# 在线编程评测与考试平台 · Go 后端

依据《在线编程评测与考试平台：系统分析与设计（Go 后端设计基线 v1.1）》与《前后端统一 OpenAPI 契约》实现的后端工程，采用 **Go 模块化单体 + MySQL Outbox + RabbitMQ + 独立 Go Worker** 架构。

## 环境要求

- **Go**：**Go 1.26.0+**（与 `judge-backend/go.mod` 及 `deploy/Dockerfile.*` 中的 `golang:1.26-bookworm` 保持一致）
- **数据库与消息队列**：MySQL 8.4+、RabbitMQ 3.13+（单机联调可用 `RABBITMQ_URL=memory://` 省略外置 RabbitMQ）
- **评测语言工具链**（运行 Worker 或 `make test` 沙箱测试时需要）：`g++`、`gcc`、`python3`、`javac` / `java`（JDK 17+）。若本机缺少某语言编译器，`make test` 中对应的沙箱用例会自动跳过（`t.Skip`）。

## 目录结构

```text
Back-end/
├── .github/workflows/ci.yml      # GitHub Actions 格式检查、静态分析、单测与真实 MySQL+MQ 集成测试
├── contracts/openapi.yaml        # 前后端统一 OpenAPI 3.0 接口契约（含 /api/v1 与 /internal/v1）
├── deploy/                       # Docker Compose、API/Worker Dockerfile 与 Nginx 同源反代参考配置
├── docs/CHANGELOG.md             # 阶段增量变更日志
├── Makefile                      # 根目录常用构建、种子数据、基础设施与测试快捷命令
└── judge-backend/                # Go 模块主目录
    ├── cmd/
    │   ├── api/                  # 主应用独立入口（公开 REST :8080 + 内部接口 :8081 + Outbox/Recovery）
    │   ├── worker/               # 评测执行器独立入口（有界槽位 + 多语言沙箱）
    │   ├── server/               # 一体化联调入口（EMBED_WORKER=true，支持 RabbitMQ 或 memory://）
    │   └── seed/                 # 幂等演示数据初始化 CLI（演示账户、3 道自编题、试卷与考试）
    ├── internal/
    │   ├── bootstrap/            # 配置加载、依赖注入组装与优雅停机
    │   ├── protocol/             # 枚举（含 CPP17/C11/PY3/JAVA17）、统一错误映射与内部通信协议 DTO
    │   ├── platform/             # MySQL、RabbitMQ（含单机 memory 队列）、内容寻址制品库与只增审计日志
    │   ├── identity/             # 登录、服务端会话、CSRF 令牌、账户管理与学生名单查询
    │   ├── problem/              # 题库、不可变版本、公开样例读取、测试点存储与参考代码校验
    │   ├── exam/                 # 试卷封存、考试状态机、发布预检、限时准入与成绩汇总发布
    │   ├── submission/           # 提交幂等、配额串行守卫、对象级授权查询与 Outbox 投递
    │   ├── judge/                # 租约领取、心跳续期、Fencing 结果回写与故障自动恢复
    │   └── worker/               # 队列消费槽位控制、评测编排、输出比对与多语言受限执行器
    ├── migrations/               # MySQL 8.4 初始化 Schema 脚本（16 张表）
    ├── tests/integration/        # 真实 MySQL + RabbitMQ 全链路集成与故障恢复测试
    └── docs/                     # 后端框架、子模块设计报告与规则编号对照表（见 judge-backend/docs/RULES_INDEX.md）
```

> 代码注释中引用的业务规则与设计编号（如 `BR-01`、`UC-04`、`ADR-02`、`§4.8.3`、`S01` 等）均可查阅 [规则与章节编号对照表](judge-backend/docs/RULES_INDEX.md)。

## 环境变量总表

下表列出后端所有二进制程序通过 `os.Getenv` / `bootstrap` 读取的环境变量：

| 变量名 | 默认值 | 必填 | 读取入口 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| `API_PUBLIC_ADDR` | `:8080` | 否 | `cmd/api`、`cmd/server` | 公开 REST 接口监听地址（`/api/v1`） |
| `API_INTERNAL_ADDR` | `:8081` | 否 | `cmd/api`、`cmd/server` | 内部评测协调接口监听地址（`/internal/v1`，禁止暴露外网） |
| `MYSQL_DSN` | 无 | 是 | `cmd/api`、`cmd/server`、`cmd/seed`、集成测试 | MySQL 8.4 连接串（需含 `parseTime=true&loc=UTC&charset=utf8mb4`） |
| `RABBITMQ_URL` | 无 | 视模式而定 | `cmd/api`、`cmd/worker`、`cmd/server`、集成测试 | AMQP 连接串；`cmd/server` 且 `EMBED_WORKER=true` 时留空或设为 `memory://` 可启用进程内内存队列 |
| `RABBITMQ_QUEUE` | `judge.submissions` | 否 | `cmd/api`、`cmd/worker`、`cmd/server` | RabbitMQ 评测通知队列名 |
| `ARTIFACT_DIR` | `./var/artifacts` | 否 | `cmd/api`、`cmd/server`、`cmd/seed` | 测试点内容寻址制品库目录 |
| `CSRF_SECRET` | 无 | 是（生产） | `cmd/api`、`cmd/server` | HMAC-SHA256 CSRF 令牌派生密钥 |
| `WORKER_SERVICE_TOKEN` | 无 | 是 | `cmd/api`、`cmd/worker`、`cmd/server` | 主应用与 Worker 间 `/internal/v1` Bearer 服务凭据 |
| `TRUSTED_ENV_DIGEST` | `gcc-12.2-cpp17-c11-py3-java17` | 否 | `cmd/api`、`cmd/server`、`cmd/seed` | 服务端受信任评测环境摘要（与 `deploy/.env.example` 一致） |
| `COOKIE_SECURE` | `false` | 否 | `cmd/api`、`cmd/server` | 为 `true` 时会话与 CSRF Cookie 启用 `Secure` 属性（HTTPS 部署开启） |
| `WORKER_ID` | `worker-1` | 否 | `cmd/worker`、`cmd/server`（`EMBED_WORKER=true`） | Worker 实例标识（写入 `judge_attempt.worker_id`） |
| `INTERNAL_API_BASE_URL` | 无（`cmd/server` 嵌入模式下自动推导为 `http://127.0.0.1<API_INTERNAL_ADDR>`） | `cmd/worker` 必填 | `cmd/worker`、`cmd/server` | 主应用内部接口基址（如 `http://127.0.0.1:8081` 或 `http://api:8081`） |
| `WORKER_SLOTS` | `2` | 否 | `cmd/worker`、`cmd/server`（`EMBED_WORKER=true`） | Worker 并发评测槽位数（正整数，同时作为 RabbitMQ Prefetch 数量） |
| `SANDBOX_MODE` | `process` | 否 | `cmd/worker`、`cmd/server`（`EMBED_WORKER=true`） | 沙箱执行模式：`process`（进程组受限执行）或 `isolate`（Linux 宿主机安装 `isolate` 且具备权限时对 C/C++ 启用 `isolate --cg`） |
| `LOG_LEVEL` | `INFO` | 否 | `cmd/api`、`cmd/worker`、`cmd/server` | JSON 结构化日志级别：`DEBUG` / `INFO` / `WARN` / `ERROR` |
| `EMBED_WORKER` | `false` | 否 | `cmd/server` | 设为 `true` 时在单进程内同时启动 API 与 Worker |

## 快速启动与前后端联调

### 1. 启动基础设施（MySQL 8.4 + RabbitMQ 3.13）

使用 Docker Compose（会自动挂载并执行初始化 SQL）：

```bash
make infra-up
```

**不使用 Docker 时的手动建表（Migration）步骤**：

若本地直接安装了 MySQL 8.4，请先创建数据库并手动导入 Schema 脚本：

```bash
mysql -h 127.0.0.1 -P 3306 -u root -p -e "CREATE DATABASE IF NOT EXISTS oj_platform CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci;"
mysql -h 127.0.0.1 -P 3306 -u root -p oj_platform < judge-backend/migrations/00001_init_p0_schema.sql
```

### 2. 初始化演示数据（幂等可重复执行）

本地执行：

```bash
MYSQL_DSN="root:root@tcp(127.0.0.1:3306)/oj_platform?parseTime=true&loc=UTC&charset=utf8mb4" \
ARTIFACT_DIR="./var/artifacts" \
make seed
```

在 Docker Compose 完整栈运行后执行（复用 `api` 容器内已编译好的 `/app/seed` 与挂载的 `artifact_data` 卷）：

```bash
docker compose -f deploy/docker-compose.yml exec api /app/seed
```

初始化后的演示账户（密码均为 `demo1234`）：
- 管理员：`admin`
- 教师：`teacher`
- 学生：`student`、`student2`

### 3. 启动后端

#### 方式 A：单机联调一体化模式（`cmd/server`）

```bash
cd judge-backend
MYSQL_DSN="root:root@tcp(127.0.0.1:3306)/oj_platform?parseTime=true&loc=UTC&charset=utf8mb4" \
RABBITMQ_URL="amqp://guest:guest@127.0.0.1:5672/" \
CSRF_SECRET="dev-csrf-secret" \
WORKER_SERVICE_TOKEN="dev-worker-token" \
ARTIFACT_DIR="./var/artifacts" \
EMBED_WORKER=true \
go run ./cmd/server
```

> 若本地未运行 RabbitMQ，可设置 `RABBITMQ_URL=memory://` 配合 `EMBED_WORKER=true` 在单机进程内完成 Outbox -> Worker 联调；生产环境与 Docker Compose 固定使用真实 RabbitMQ。

#### 方式 B：分离部署模式（`cmd/api` + `cmd/worker`，内部端口 `:8081`）

先启动主应用（监听公开端口 `:8080` 与内部端口 `:8081`）：

```bash
cd judge-backend
API_PUBLIC_ADDR=":8080" \
API_INTERNAL_ADDR=":8081" \
MYSQL_DSN="root:root@tcp(127.0.0.1:3306)/oj_platform?parseTime=true&loc=UTC&charset=utf8mb4" \
RABBITMQ_URL="amqp://guest:guest@127.0.0.1:5672/" \
CSRF_SECRET="replace-with-32-byte-secret" \
WORKER_SERVICE_TOKEN="replace-with-32-byte-worker-token" \
ARTIFACT_DIR="./var/artifacts" \
go run ./cmd/api
```

再启动独立评测执行器（通过内部端口 `8081` 与主应用通信，不直接连接 MySQL）：

```bash
cd judge-backend
WORKER_ID="worker-1" \
INTERNAL_API_BASE_URL="http://127.0.0.1:8081" \
WORKER_SERVICE_TOKEN="replace-with-32-byte-worker-token" \
RABBITMQ_URL="amqp://guest:guest@127.0.0.1:5672/" \
WORKER_SLOTS=2 \
SANDBOX_MODE=process \
go run ./cmd/worker
```

> 也可直接使用 Docker Compose 启动完整分离栈：`cp deploy/.env.example deploy/.env` 并修改密钥后运行 `docker compose -f deploy/docker-compose.yml up -d --build`，再执行 `docker compose -f deploy/docker-compose.yml exec api /app/seed`。
> **关于 `deploy/nginx.conf`**：该文件为生产环境同源反向代理参考模板（负责托管前端 SPA、反代 `/api/` 至 `api:8080` 并显式阻断 `/internal/`），**未接入** `deploy/docker-compose.yml`，部署时请按实际域名与 TLS 证书自行挂载至宿主机或独立 Nginx 容器。

### 4. 启动前端真实联调

在 `Front-end/judge-front` 目录运行：

```bash
npm run dev:real
```

浏览器访问 <http://127.0.0.1:5173>，所有 `/api/v1` 请求通过 Vite 同源代理转发至 `http://127.0.0.1:8080`。

## 常用命令

```bash
make fmt               # 格式化 Go 源码
make vet               # Go 静态检查
make test              # 单元测试 + httptest + 多语言 7 类判定沙箱测试（开启 -race，缺编译器时对应沙箱用例自动 skip）
make build             # 编译 bin/api、bin/worker、bin/server、bin/seed
make test-integration  # 运行真实 MySQL + RabbitMQ 全链路集成测试
make infra-up          # 启动 Docker Compose 中的 MySQL 与 RabbitMQ
make infra-down        # 停止基础设施容器
```

## 分支与协作约定

- `main`：稳定主干分支，仅合入通过 CI 的阶段性可工作增量。
- `dev`：日常开发集成分支，各模块成员从 `dev` 切出功能分支并通过 Pull Request 合并。
