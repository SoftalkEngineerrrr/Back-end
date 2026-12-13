# 01. API 契约与数据模型全景

> **文档定位**: 全栈四方契约（`contracts/openapi.yaml` ↔ Go Handler ↔ 前端 `client.ts`/`types.ts` ↔ `api/mock/*`）与 MySQL 16 表数据模型、索引及全仓统一锁序的权威全景参考。  
> **数据基线**: Round 2 修复后终态（含 `00001_init_p0_schema.sql` + `00002_round2_indexes_and_constraints.sql`）

---

## 1. API 契约全景（公开 `/api/v1` + 内部 `/internal/v1`）

### 1.1 认证、个人与通用接口

| 方法与路径 | 角色权限 | 后端 Handler | 前端 `client.ts` | 核心契约与 Round 2 加固要点 |
| :--- | :---: | :--- | :--- | :--- |
| `GET /api/v1/health` | 公开 | `bootstrap.healthHandler` | — | 健康检查探针（供 Docker `HEALTHCHECK` 与负载均衡调用） |
| `POST /api/v1/auth/login` | 公开 | `identity.AuthHandler.Login` | `authApi.login` | IP+用户名 5m/10 次滑动限流（超限 429 + `Retry-After: 60`）；占位 `dummyBcryptHash` 恒定耗时防枚举；停用统一返 401 |
| `POST /api/v1/auth/logout` | 已登录 | `identity.AuthHandler.Logout` | `authApi.logout` | 撤销服务端 `web_session`；前端清理用户草稿、`sessionStorage` 及标程缓存 |
| `GET /api/v1/me` | 已登录 | `identity.AuthHandler.Me` | `authApi.me` | 返回当前 `UserSummary`、`serverTime`（UTC）与 `csrfToken` |
| `GET /api/v1/problems` | 已登录 | `problem.ProblemHandler.ListPublic` | `problemApi.list` | 分页（`MaxPage=10000`）、`keyword` 与 `difficulty` 过滤，仅返回 `PUBLIC` + `ACTIVE` + 已发布版本 |
| `GET /api/v1/problems/{id}` | 已登录 | `problem.ProblemHandler.GetPublic` | `problemApi.detail` | 返回当前 `READY` 版本题面、限制与仅公开样例；越权/未公开统一返 404 |

### 1.2 教师题库、试卷与考试管理接口

| 方法与路径 | 角色权限 | 后端 Handler | 前端 `client.ts` | 核心契约与 Round 2 加固要点 |
| :--- | :---: | :--- | :--- | :--- |
| `GET /api/v1/teacher/problems` | `TEACHER` / `ADMIN` | `problem.ProblemHandler.ListTeacherProblems` | `teacherApi.problems` | 支持 `keyword` 与 `difficulty` 过滤（Round 2 补齐 `difficulty` 对称过滤） |
| `POST /api/v1/teacher/problems` | `TEACHER` / `ADMIN` | `problem.ProblemHandler.Create` | `teacherApi.createProblem` | 创建题目与首个 `DRAFT` 版本 |
| `GET /api/v1/teacher/problem-versions/{id}` | `TEACHER` / `ADMIN` | `problem.ProblemHandler.GetVersion` | `teacherApi.version` | 返回版本详情（含 `DRAFT` / `VALIDATING` / `READY` 状态与测试点摘要） |
| `POST /api/v1/teacher/problems/{id}/versions` | `TEACHER` / `ADMIN` | `problem.ProblemHandler.ForkVersion` | `teacherApi.createVersion` | 派生新 `DRAFT` 版本 |
| `PUT /api/v1/teacher/problem-versions/{id}` | `TEACHER` / `ADMIN` | `problem.ProblemHandler.UpdateDraft` | `teacherApi.saveVersion` | `outputLimitBytes <= 1048576`（1 MiB），前后端边界一致；乐观锁 `revision` |
| `POST /api/v1/teacher/problem-versions/{id}/cases` | `TEACHER` / `ADMIN` | `problem.ProblemHandler.UploadCase` | `teacherApi.uploadCase` | 按 `Content-Type` 兼容 JSON 单侧与 multipart 双文件；先做归属与 `DRAFT` 预检再写 `tmp`（防磁盘耗尽），失败即时 `DeleteTemp` 并支持内容寻址 SHA-256 原子提交 |
| `POST /api/v1/teacher/problem-versions/{id}/validate` | `TEACHER` / `ADMIN` | `problem.ProblemHandler.Validate` | `teacherApi.validate` | 返回 `202` 含 `submissionId`、`validationSubmissionId`、`status: VALIDATING`；回调严格绑定 `submissionID` |
| `POST /api/v1/teacher/problems/{id}/publish` | `TEACHER` / `ADMIN` | `problem.ProblemHandler.Publish` | `teacherApi.publishProblem` | 校验目标版本已为 `READY`（标程 AC 冻结）后，单事务更新 `problem.current_version_id` 与 `visibility` |
| `GET /api/v1/teacher/ready-versions` | `TEACHER` / `ADMIN` | `problem.ProblemHandler.ListReadyVersions` | `teacherApi.readyVersions` | 仅返回本人名下或 `PUBLIC` 的已就绪版本 |
| `GET /api/v1/teacher/papers` / `POST` / `GET /{id}` | `TEACHER` / `ADMIN` | `exam.ExamHandler.*Paper*` | `teacherApi.*Paper*` | 试卷管理（`DRAFT` / `SEALED`），前端支持复用 `SEALED` 试卷建考 |
| `PUT /api/v1/teacher/papers/{id}/items` | `TEACHER` / `ADMIN` | `exam.ExamHandler.UpdatePaperItems` | `teacherApi.replacePaperItems` | 校验 `problemVersionId` 归属/可见性（防 IDOR）、`ordinal`/题目去重及卷面总分 `<= 10000` |
| `GET /api/v1/teacher/students` | `TEACHER` / `ADMIN` | `identity.AdminUserHandler.ListActiveStudents` | `teacherApi.students` | 已移除 100 人硬编码截断，支持完整活跃学生列表 |
| `GET/POST /api/v1/teacher/exams` & `GET /api/v1/teacher/exams/{id}` | `TEACHER` / `ADMIN` | `exam.ExamHandler.*Exam*` | `teacherApi.*Exam*` | 考试列表、创建与详情查询（时间窗 `<= 8h`） |
| `PUT /api/v1/teacher/exams/{id}/members` | `TEACHER` / `ADMIN` | `exam.ExamHandler.ReplaceMembers` | `teacherApi.setMembers` | 校验名单用户均为活跃 `STUDENT` |
| `GET /api/v1/teacher/exams/{id}/publish-check` | `TEACHER` / `ADMIN` | `exam.ExamHandler.CheckPublish` | `teacherApi.checkExam` | 校验总分 `<= 10000`、题目可访问性，并对 `PUBLIC` 题入卷输出 `PUBLIC_PROBLEM_IN_EXAM` 告警 |
| `POST /api/v1/teacher/exams/{id}/publish` / `/cancel` | `TEACHER` / `ADMIN` | `exam.ExamHandler.PublishExam` / `CancelExam` | `teacherApi.publishExam` / `cancelExam` | 发布原子封存试卷并复核归属；`DRAFT` 与 `SCHEDULED` 均允许取消 |
| `GET /api/v1/teacher/exams/{id}/grades` / `POST /publish` | `TEACHER` / `ADMIN` | `exam.ExamHandler.PreviewGrades` / `PublishGrades` | `teacherApi.grades` / `publishGrades` | `SYSTEM_ERROR` 阻断发分；按 `recordID` 升序聚合最高分并补建缺考 0 分记录 |

### 1.3 学生考试与提交评测接口

| 方法与路径 | 角色权限 | 后端 Handler | 前端 `client.ts` | 核心契约与 Round 2 加固要点 |
| :--- | :---: | :--- | :--- | :--- |
| `GET /api/v1/exams` | 已登录 | `exam.ExamHandler.ListExams` | `examApi.list` | 过滤 `DRAFT` 考试，返回 DB UTC 归一化状态 |
| `GET /api/v1/exams/{id}` | 已登录（成员/教师/`ADMIN`） | `exam.ExamHandler.GetExam` | `examApi.detail` | 非所有者访问 `DRAFT` 统一返 `404` |
| `POST /api/v1/exams/{id}/enter` | `STUDENT` | `exam.ExamHandler.EnterExam` | `examApi.enter` | 事务内 `LockExamByID`，白名单**仅放行 `RUNNING`**（拒绝 `GRADING`/`CLOSED` 补写 `joined_at`） |
| `GET /api/v1/exams/{id}/problems/{problemId}` | 成员 / 教师 | `exam.ExamHandler.GetExamProblem` | `examApi.problem` | 考试期读取固定考卷版本题面 |
| `GET /api/v1/exams/{id}/my-grade` | `STUDENT` | `exam.ExamHandler.GetMyGrade` | `examApi.myGrade` | 非所有者对 `DRAFT` 考试统一返 `404`；未发布返 `published=false, items=[]` |
| `POST /api/v1/submissions` | 已登录 | `submission.Handler.Submit` | `submissionApi.submit` | D1 纯参数校验前置；先判考试成员再查考题（消枚举）；`Idempotency-Key` 幂等；返回 `202` |
| `GET /api/v1/submissions` | 已登录 | `submission.QueryHandler.List` | `submissionApi.list` | 按角色与考试归属隔离；支持 `examId`/`problemId`/`context`/`status`/`verdict` |
| `GET /api/v1/submissions/{id}` | 本人 / 所属考师 / `ADMIN` | `submission.QueryHandler.Get` | `submissionApi.detail` | 考试 `VERDICT_ONLY` 屏蔽 `cases`/`totalCaseCount`，允许查看 `compileLog`，学生视角脱敏 `workerId`/`infraErrorCode` |

### 1.4 管理员与内部 Worker 接口

| 方法与路径 | 角色权限 | 后端 Handler | 前端 `client.ts` | 核心契约与 Round 2 加固要点 |
| :--- | :---: | :--- | :--- | :--- |
| `GET/POST /api/v1/admin/users` & `PATCH /{id}/status` | `ADMIN` | `identity.AdminUserHandler.*User*` | `adminApi.*User*` | 校验 `role` 枚举与 8–72B 密码；禁止停用自身（409）；`PATCH` 稳定返 `200 UserSummary` |
| `GET /api/v1/admin/judge/tasks` | `ADMIN` | `judge.AdminJudgeHandler.ListTasks` | `adminApi.tasks` | `status=""` 返回全量任务（前端标签与 Mock 已对齐）；返回 `userId`/`retryCount` 等全字段 |
| `POST /api/v1/admin/submissions/{id}/recover` | `ADMIN` | `judge.AdminJudgeHandler.RecoverSubmission` | `adminApi.recover` | 强制 UUID `Idempotency-Key`；仅允许 `FAILED` 且非 `VALIDATION`/非 `CLOSED` 考试；校验 `system_guard` 上限 |
| `GET /api/v1/admin/audit` | `ADMIN` | `identity.AdminUserHandler.ListAudit` | `adminApi.audit` | 只增审计日志分页查询 |
| `POST /internal/v1/attempts/{id}/claim` | Worker Bearer | `judge.InternalJudgeHandler.Claim` | — | 单表锁序 `submission → judge_attempt` 抢占租约，不锁只读 `problem_version` |
| `POST /internal/v1/attempts/{id}/heartbeat` | Worker Bearer | `judge.InternalJudgeHandler.Heartbeat` | — | `clientFoundRows=true` 精确区分幂等续租与 `STALE_LEASE` |
| `POST /internal/v1/attempts/{id}/phase` | Worker Bearer | `judge.InternalJudgeHandler.UpdatePhase` | — | 校验阶段枚举合法性 |
| `GET /internal/v1/attempts/{id}/artifacts/{caseId}/{kind}` | Worker Bearer | `judge.InternalJudgeHandler.DownloadArtifact` | — | 归属或租约无效统一返 `404` |
| `POST /internal/v1/attempts/{id}/result` | Worker Bearer | `judge.InternalJudgeHandler.ReportResult` | — | 校验 `verdict` 枚举、`testCaseId` 归属、`AC` 完整性、非样例预览置空、`CompileLog <= 60000B` |
| `POST /internal/v1/attempts/{id}/infra-failure` | Worker Bearer | `judge.InternalJudgeHandler.ReportInfraFailure` | — | Worker 使用独立 `Background()+5s` 上下文上报，避免被已取消 `ctx` 阻断 |

---

## 2. MySQL 16 表数据模型与索引全景

### 2.1 实体关系图（ER Diagram）

```mermaid
erDiagram
    app_user ||--o{ web_session : "拥有会话"
    app_user ||--o{ problem : "创建题目"
    problem ||--|{ problem_version : "包含版本"
    problem_version ||--|{ test_case : "包含测试点"
    app_user ||--o{ paper : "创建试卷"
    paper ||--|{ paper_item : "包含题项"
    problem_version ||--o{ paper_item : "被引用"
    paper ||--o{ exam : "关联考试"
    exam ||--|{ exam_member : "参考名单"
    exam ||--o{ exam_record : "考勤与总分"
    app_user ||--o{ submission : "发起提交"
    problem_version ||--o{ submission : "评测版本"
    submission ||--|{ judge_attempt : "评测尝试"
    judge_attempt ||--o{ case_result : "逐点结果"
    judge_attempt ||--o{ outbox_event : "异步事件"
    app_user ||--o{ audit_log : "审计留痕"
```

### 2.2 核心表结构、CHECK 约束与 Round 2 增量索引

| 分域 | 数据表 | 核心约束与索引（含 `00002_round2_indexes_and_constraints.sql`） |
| :--- | :--- | :--- |
| **身份与全局** | `app_user`, `web_session`, `system_guard`, `audit_log` | `UQ_user_username`, `UQ_session_token`, `system_guard(id=1, max_pending=200)`, `audit_log.request_id CHAR(36) ASCII`（入口中间件强校验 UUIDv4） |
| **题库域** | `problem`, `problem_version`, `test_case` | `problem_version`: `output_limit_bytes <= 1048576`, 乐观锁 `revision`；`test_case`: `ordinal 1..10`, 内容寻址 SHA-256 摘要 |
| **试卷与考试域** | `paper`, `paper_item`, `exam`, `exam_member`, `exam_record` | `paper_item`: `full_score <= 1000`, `ordinal 1..20`（服务层强制总分 `<= 10000`）；`exam_record`: `UQ_exam_record`, `total_score <= 10000` |
| **提交与判题域** | `submission`, `judge_attempt`, `case_result`, `outbox_event` | `UQ_submission_idempotency`, `chk_submission_context`, `IX_submission_user_status(user_id, status)`（Round 2 新增）, `UQ_attempt_no`, `UQ_case_result`, `IX_outbox_token(publish_token)`（Round 2 新增） |

---

## 3. 全仓统一数据库锁序（防 AB-BA 死锁契约）

所有跨多表的事务写操作（含 `SELECT ... FOR UPDATE`）**必须**严格遵守以下由上至下的单向偏序，且禁止使用多表 `JOIN ... FOR UPDATE` 隐式锁驱动：

```text
system_guard(1) → app_user → exam → paper → problem → problem_version → exam_record → submission → judge_attempt
```

- **事务隔离级别**：`NormalizeDSN` 统一注入 `transaction_isolation='READ-COMMITTED'`、`loc=UTC` 与 `clientFoundRows=true`。
- **关键防死锁拆分点**：`ClaimAttempt` 先锁 `submission` 再锁 `judge_attempt`（只读 `problem_version` 不加排他锁）；`ValidateVersion` 通过 `LockQuotaForValidation` 先锁 `system_guard → app_user` 再锁题；`PublishGrades` 按 `recordID` 升序更新 `exam_record`。
