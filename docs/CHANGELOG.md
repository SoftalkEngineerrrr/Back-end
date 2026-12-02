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
