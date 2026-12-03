# Changelog — Back-end (`judge-backend`)

本项目严格按敏捷增量节奏推进，每次迭代与阶段改动均同步登记在本日志与 Git 提交历史中。

## [Unreleased]

### M1 — 文档先行与 OpenAPI 契约冻结 (2026-12-02)
- 新增 `contracts/openapi.yaml`，统一前后端 `/api/v1` REST 契约与 `/internal/v1` 内部评测协议；
- 梳理前后端 DTO 字段差异与缺失的 11 个教师/管理员只读及预检接口，确立 M2–M7 实施路线。

### M2 — 后端接口补齐与前后端契约全面对齐 (2026-12-02)
- `internal/protocol`：扩展支持 `CPP17`/`C11`/`PY3`/`JAVA17` 四种语言，细化 `EXAM_NOT_ACTIVE` 与 `PUBLISH_BLOCKED` 业务错误码；
- `internal/identity`：登录/会话接口对齐 `{ user, serverTime, csrfToken }` 并同步下发 `csrf_token` Cookie；新增 `GET /admin/users`、`GET /admin/audit`、`GET /teacher/students`，`PATCH /admin/users/{id}/status` 返回更新后用户概要；
- `internal/problem`：实现公开题库关键词与难度筛选及公开样例内容读取（严格屏蔽隐藏测试点，BR-08）；新增 `GET /teacher/problems`、`GET /teacher/problem-versions/{id}`、`GET /teacher/ready-versions`；测试点上传兼容 JSON 单侧增量与 multipart 双文件；复制版本时同步复用测试点元数据；
- `internal/exam`：新增 `GET /teacher/papers`、`GET /teacher/papers/{id}`、`GET /teacher/exams`、`GET /teacher/exams/{id}`、`GET /teacher/exams/{id}/publish-check`；对齐 `ExamDetail`、`ExamDraft`、`ExamGradeSummary`、`MyGrade` 与考试题面 DTO；`fullScore` 兼容 JSON 数字与十进制字符串（内部仍以整数分汇总）；
- `internal/submission` & `internal/judge`：提交列表支持多维筛选，详情返回完整 `SubmissionDetail`（含 `attempts` 与严格 BR-08/BR-12 反馈过滤）；运维任务列表支持 `status` 过滤并返回完整 `JudgeTaskRow`，人工恢复返回 `attemptNo` 与 `status`。

### M3 — 多语言真实评测引擎与资源限制升级 (2026-12-02)
- `internal/worker/sandbox.go`：扩展支持 `CPP17`、`C11`、`PY3`、`JAVA17` 四语言隔离编译与受限运行；
- 进程组执行模式：新增独立进程组（`Setpgid`）防子进程泄漏、实时 stdout 截断检测 `OLE`、基于 `syscall.Rusage` 采集真实 CPU/Wall/峰值内存（兼容 Linux KiB 与 macOS Bytes）、POSIX 终止信号提取 `RE`、超时整组强杀 `TLE`；
- Linux 隔离模式：`SANDBOX_MODE=isolate` 下实现 Linux `isolate --cg --processes=16` 调用与元数据解析代码路径（仅针对 C/C++；当前 Worker 镜像未预装 `isolate` 且以非 root 运行，默认及 PY3/JAVA17 均回退至 `process` 模式）；
- `internal/worker/sandbox_test.go`：新增 7 类真实判定（AC/WA/CE/TLE/MLE/RE/OLE）与 4 语言真实编译运行测试，`go test -race` 全部通过。

### M4 — 演示种子数据与 Docker 容器化部署方案 (2026-12-02)
- 新增 `judge-backend/cmd/seed`：幂等初始化 `admin`/`teacher`/`student`/`student2` 账户（默认密码 `demo1234`）、3 道含真实公开样例与隐藏测试点的自编题、封存试卷与 2 场演示考试（进行中 + 未开考）；
- 新增 `deploy/` 容器化部署套件：`docker-compose.yml`、`Dockerfile.api`、`Dockerfile.worker`、`nginx.conf`（同源反代 SPA 与 `/api/` 并阻断 `/internal/`）、`.env.example`；
- 更新 `Makefile` 增加 `bin/seed`、`seed`、`infra-up`、`infra-down` 目标。

### M5 — 完整测试体系与单机联调内存队列支持 (2026-12-02)
- `internal/platform/rabbitmq/memory.go` & `cmd/server/main.go`：新增 `MemoryBroker`，在 `EMBED_WORKER=true` 且 `RABBITMQ_URL=memory://` 时支持无外置 MQ 的单机联调；生产与 CI 仍使用真实 RabbitMQ；
- `internal/submission/policy_test.go`：补全 8 条基本路径（BP-01..BP-08）、多字节 UTF-8 65536/65537 边界、2 秒提交间隔与考试语言白名单单元测试；
- `internal/identity/handler_test.go`：新增 `httptest` 接口契约测试，覆盖登录态、`/me`（`serverTime`+`csrfToken`）、CSRF 写保护与角色权限拦截；
- `tests/integration/e2e_integration_test.go`：新增真实 MySQL 8.4 + RabbitMQ 3.13 + API + Worker 全链路端到端集成测试，覆盖 FT-01..FT-10、BR-08/BR-12/BR-14、IT-01（幂等）与 IT-08（重复回报幂等）。

### M6 & M7 — 前后端全栈真实联调验证与文档收尾 (2026-12-02)
- 完成与 `SoftalkEngineerrrr/Front-end` (`feat/backend-integration`, `VITE_USE_MOCK=false`) 的真实全栈浏览器联调（MySQL 8.4 + Go 主应用 + Go Worker `worker-1`），验证学生（C++17 练习 AC 1ms/1.81MB + 考试 Python 3 AC `VERDICT_ONLY`）、教师（题库版本 + 考试成绩汇总）、管理员（运维队列 + 账户管理 + 会话注销落库）三条主链路 0 控制台报错、0 HTTP 5xx；
- GitHub Actions CI (`#46845904987`) 单元/静态检查与真实 MySQL 8.4 + RabbitMQ 3.13 集成测试全绿通过，同步合入 `main` 主干。

### M8 — 代码清晰度重构、文档纠偏与 OpenAPI 契约补全 (2026-12-03)
- **构建与部署一致化（P0-3 / P0-6）**：`deploy/Dockerfile.api` 与 `deploy/Dockerfile.worker` 升级至 `golang:1.26-bookworm` 对齐 `go.mod`（`go 1.26.0`）；`TRUSTED_ENV_DIGEST` 默认值统一为 `gcc-12.2-cpp17-c11-py3-java17`；`SANDBOX_MODE` 收敛至 `bootstrap.WorkerConfig`，`cmd/api` 与 `cmd/worker` 统一支持 `LOG_LEVEL`；更新根目录 `README.md` 补齐 Go 版本要求、全量环境变量总表、分离部署、手动迁移、Docker 内执行 `seed`、`make test` 工具链说明与 `nginx.conf` 说明；
- **设计文档纠偏与规则索引（P0-4 / P3-8）**：修正 `DESIGN_REPORT.md` 与 `judge_worker_report.md` 中关于期望输出位置、内部明文 HTTP（`:8081`）、`isolate` 当前容器状态、4 个命令入口与可配置 `WORKER_SLOTS` 的描述；新增 `judge-backend/docs/RULES_INDEX.md` 映射全部注释规则与章节编号；
- **模块解耦与结构重构（P3-4 / P3-5）**：新增 `internal/httpx`（`RespondError`、`Principal`、`ParsePage`、`PathUint64`）与 `protocol.Principal`，解除 `problem`/`submission`/`judge`/`exam` 对 `identity` 的依赖并消除重复分页归一化；将 `exam/service.go` 拆分为 `paper.go`/`exam.go`/`grading.go`，拆分 `runWithProcessGroup`/`Judge`/`FindViewDetail` 等超长函数，移除死代码 `computeGradeRows` 与 `ExamService.ListExams`；
- **错误处理与常量统一（P3-6 / P3-7）**：区分 DB 故障（500）与资源不存在/无权（404），`MapErrorToHTTP` 对验证/冲突错误仅返回哨兵提示而不泄露内部 wrap 链；修复 `submission/mysql/repository.go` 中 `*item.ContentHash` 潜在空指针解引用；收拢魔法数至 `internal/protocol/constants.go` 并统一考试提交窗口及 `allowed_languages` 解析兜底（安全默认仅 `CPP17`）；
- **单测与 OpenAPI 补全（P3-9）**：新增 `protocol/errors_test.go`、`httpx/httpx_test.go`、`exam/grading_test.go`、`worker/orchestrator_test.go` 及导出方法 Go doc 注释；补全 `contracts/openapi.yaml` 全部 DTO `components/schemas`、查询参数、`/auth/login` 请求体与 6 条 `/internal/v1/attempts/*` 内部评测接口。
