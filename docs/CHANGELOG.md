# Changelog — Back-end (`judge-backend`)

本项目严格按敏捷增量节奏推进，每次迭代与阶段改动均同步登记在本日志与 Git 提交历史中。

## [Unreleased]

### M1 — 文档先行与 OpenAPI 契约冻结 (2026-12-02)
- 新增 `contracts/openapi.yaml`，统一前后端 `/api/v1` REST 契约与 `/internal/v1` 内部评测协议；
- 梳理前后端 DTO 字段差异与缺失的 11 个教师/管理员只读及预检接口，确立 M2–M7 实施路线。
