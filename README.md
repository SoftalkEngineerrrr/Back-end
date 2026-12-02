# 在线编程评测与考试平台 · Go 后端

依据《在线编程评测与考试平台：系统分析与设计（Go 后端设计基线 v1.1）》与《前后端统一 OpenAPI 契约》实现的后端工程，采用 **Go 模块化单体 + MySQL Outbox + RabbitMQ + 独立 Go Worker** 架构。

## 目录结构

```text
Back-end/
├── .github/workflows/ci.yml      # GitHub Actions 格式检查、静态分析、单测与真实 MySQL+MQ 集成测试
├── contracts/openapi.yaml        # 前后端统一 OpenAPI 3.0 接口契约
├── deploy/                       # Docker Compose、API/Worker Dockerfile 与 Nginx 同源反代配置
├── docs/CHANGELOG.md             # 阶段增量变更日志
├── Makefile                      # 根目录常用构建、种子数据、基础设施与测试快捷命令
└── judge-backend/                # Go 模块主目录
    ├── cmd/
    │   ├── api/                  # 主应用独立入口（公开 REST + 内部接口 + Outbox/Recovery）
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
    └── docs/                     # 后端框架与各子模块设计报告
```

## 快速启动与前后端联调

### 1. 启动基础设施（MySQL 8.4 + RabbitMQ 3.13）

```bash
make infra-up
```

### 2. 初始化演示数据（幂等可重复执行）

```bash
MYSQL_DSN="root:root@tcp(127.0.0.1:3306)/oj_platform?parseTime=true&loc=UTC&charset=utf8mb4" \
ARTIFACT_DIR="./var/artifacts" \
make seed
```

初始化后的演示账户（密码均为 `demo1234`）：
- 管理员：`admin`
- 教师：`teacher`
- 学生：`student`、`student2`

### 3. 启动后端（推荐单机联调一体化模式）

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
make test              # 单元测试 + httptest + 多语言 7 类判定沙箱测试（开启 -race）
make build             # 编译 bin/api、bin/worker、bin/server、bin/seed
make test-integration  # 运行真实 MySQL + RabbitMQ 全链路集成测试
make infra-up          # 启动 Docker Compose 中的 MySQL 与 RabbitMQ
make infra-down        # 停止基础设施容器
```

## 分支与协作约定

- `main`：稳定主干分支，仅合入通过 CI 的阶段性可工作增量。
- `dev`：日常开发集成分支，各模块成员从 `dev` 切出功能分支并通过 Pull Request 合并。
