# 「在线编程评测与考试平台」全量软件工程审计总报告

> **审计基准**: 课程课件 `Ch1–Ch3`（优良软件属性、Ariane 5 边界容错、V 字模型 5 级测试、需求工程五维检查与多视点场景、双向可追溯性） & Ian Sommerville《软件工程》（第 10 版 `Ch.4–8`、`Ch.10–14`、`Ch.24–25`）  
> **审计范围**: `Back-end/`（79 个 Go/SQL/OpenAPI/部署文件，17,175 行）与 `Front-end/judge-front/`（69 个 Vue 3/TS/CSS/工程配置与测试文件，13,470 行）  
> **文档编排与总装**: `doc-editor`（联合 `qa-engineer`、`sys-analyst`、`architect`、`sec-engineer`、`be-dev`、`fe-dev` 协同完成）  
> **审计铁律**: 全程只读审计与独立 PoC 验证，未修改任何前后端业务源码及既有测试文件。

---

## 1. 执行摘要（Executive Summary）

**Round 1 审计基线判定：不达标（发现 6 项 P0 阻断）。**  
**Round 2（Wave 0–2）变更验收结论：已通过双独立变更复审与全仓回归验证（PASS）—— 全仓 6 项 P0 阻断已 6/6 清零，21 项 P1 已闭环 20 项，后端测试覆盖率由 12.9% 提升至 27.9%，前端 Vitest 用例由 16 条增至 37 条且消除 2.7MB 分包告警。详细变更验收见 [07_Wave0-2修复与变更验收报告.md](./07_Wave0-2修复与变更验收报告.md)。**

经 6 位领域专家并行审计、交叉 Walkthrough 质询对质与独立 PoC 实证，平台在**架构骨架与基础工程基线**上表现良好——双进程分离（API/Worker）、MySQL 参数化绑定（**全仓无 SQL 注入**）、内容寻址制品存储、Outbox + Lease Fencing 机制以及前端 TypeScript 严格检查/ESLint 均已具备扎实雏形；但在**判题沙箱隔离、异步队列可靠性、数据库并发锁序、跨教师访问控制、域约束边界（Ariane 5 溢出）及全栈契约一致性**方面存在系统性缺口。

- **原始发现与去重合并结果**：6 份专项报告共识别原始缺陷记录 **106 条**（去重合并后为 **37 项** 独立全仓缺陷，见 [AUDIT_MASTER_BACKLOG.md](./AUDIT_MASTER_BACKLOG.md)）：
  - **P0（阻断 / 致命）**：**6 项**（`ISSUE-001` ~ `ISSUE-006`）—— 涉及沙箱零隔离与编译期泄密、队列提前 ACK 丢任务、跨教师私有题 IDOR、4 组 AB-BA 数据库死锁、以及试卷总分 20,000 溢出 `exam_record <= 10,000` CHECK 致发分 500 阻断。
  - **P1（严重）**：**21 项**（`ISSUE-007` ~ `ISSUE-027`）—— 涉及考试状态机泄密与闭卷补签、人工恢复语义错误、内部结果校验缺失、`Outbox` 膨胀、前端 401 死循环、标程 `localStorage` 泄密、Composables 并发竞态、四方契约漂移与测试覆盖率严重不足（后端 12.9%、前端 4/69 文件）。
  - **P2（一般）**：**8 项**（`ISSUE-028` ~ `ISSUE-035`）—— 涉及内部拓扑泄露、`ListActiveStudents` 100 人硬截断、`MarkdownView` 渲染与纵深防御、时钟篡改、资源泄漏与环境声明漂移。
  - **P3（轻微 / 优化）**：**2 项**（`ISSUE-036` ~ `ISSUE-037`）—— 涉及平台包跨层耦合、仓库残留产物与边缘 UI 体验。

---

## 2. 系统健康度仪表盘

| 评估维度 | 实测基线 / 关键指标 | 健康度 | 核心结论与阻断项 |
| :--- | :--- | :---: | :--- |
| **静态与编译基线** | `go vet` 0 告警；`tsc --noEmit` 0 错；`eslint` 0 错；`vite build` 606ms | **良** | 仅 `editor.api` 单包 `2,702.29 kB` 超 2000 kB 阈值告警（`ISSUE-032`） |
| **自动化测试覆盖** | Go `go test -race` 0 竞态，但语句覆盖率 **12.9%**（10/18 包 0%）；前端 **4/69** 文件（16 用例） | **差** | 中上层（集成/压力/E2E）系统性缺失，`runWithIsolate` 为 **0.0%**（`ISSUE-027`） |
| **安全性与沙箱隔离** | 发现 5 项 P0 安全/容错漏洞；**全仓无 SQL 注入**，无裸 `<script>` 直注 XSS | **危（不达标）** | `process` 默认无隔离、`isolate` 缺 meta Fail-Open、跨教师 IDOR、标程滞留（`ISSUE-001/002/004/020`） |
| **并发与数据一致性** | 4 组确定性 AB-BA 死锁环路；连接池隔离级别退化；试卷总分 `20000 > 10000` | **危（不达标）** | 高并发触发 MySQL 1213 死锁，且满卷发分必炸 CHECK 500（`ISSUE-005/006/014`） |
| **异步可靠性与弹性** | 队列异步派发前提前 ACK；Confirm 通道错位；`reportInfra` 复用取消态 `ctx` | **危（不达标）** | Worker 宕机窗口直接丢任务，故障恢复被迫等待 30s 租约过期（`ISSUE-003/011/016`） |
| **需求与四方契约** | Ch3 P158 五维检查 **69 / 100**；OpenAPI ↔ Go ↔ FE ↔ Mock 存在 **14 处** 漂移 | **差（不达标）** | `Recover`、`ListTasks`、`outputLimit`、`EnterExam`、Mock 行为多处背离规约（`ISSUE-008/025/026`） |

---

## 3. PPT / Sommerville 五维达标评估

依据课程课件 `Ch1–Ch3` 与 Sommerville《软件工程》核心工程准则，对系统做五维综合定级：

| 工程维度 | 对应课程 / Sommerville 标准 | 达标判定 | 关键事实依据 |
| :--- | :--- | :---: | :--- |
| **1. 需求有效性 & 规约一致性** | 课件 `Ch2 P23`、`Ch3 P158` 五维检查 & `P162` 双向可追溯 | **不达标（69/100）** | 11 个 P0 用例仅 3 个主流程无阻断偏差；四方契约存在 14 处明确漂移，6 项 NFR 缺乏自动化回归验证。 |
| **2. 架构完整性 & 并发控制** | 课件 `Ch2 P21` 设计四要素；Sommerville `Ch.6–7`、`Ch.24` | **部分达标** | 分层与显式注入骨架良好，但存在 4 组 AB-BA 死锁、`system_guard(1)` 全局单行锁热点、提前 ACK 与 `logging` 跨层耦合。 |
| **3. 可依赖性与纵深防御** | 课件 `Ch1 §4`、`Ch3 P16/P18`；Sommerville `Ch.10–14` | **不达标** | 判题沙箱默认无 OS/网络/编译隔离、跨教师私有题 IDOR、`DRAFT` 考试与闭卷考勤漏洞、Compose 直曝端口与弱凭据。 |
| **4. 边界容错（Ariane 5 准则）** | 课件 `Ch1` Ariane 5 边界失效；Sommerville `Ch.8.1` | **不达标** | 试卷总分 20,000 vs 10,000、`CompileLog` 65,536 vs 65,535、`outputLimit` 16MB vs 1MB、`parseScoreCents("-0.50")=+50`、`ListActiveStudents` 100 人截断。 |
| **5. 测试验证与配置管理** | 课件 `Ch2 P24–P25` V 字模型；Sommerville `Ch.8`、`Ch.25` | **不达标** | 后端覆盖率 12.9%、前端 4/69 文件；集成测试离线跳过、无压力与 E2E 测试；镜像缺 `isolate` 且编译器版本三方不一致、前端缺 CI。 |

---

## 4. 系统高危风险热力与架构拓扑图

```mermaid
flowchart TD
    subgraph FE["前端 Vue 3 (P1×10, P2×9, P3×3)"]
        FE_Auth["认证与存储: 401 死循环 / 标程残留 localStorage (ISSUE-019, 020)"]
        FE_Comp["Composables: 轮询重入 / 幂等键僵死 / 草稿串写 (ISSUE-021)"]
        FE_UI["视图与契约: SCHEDULED 取消锁死 / 四方契约漂移 (ISSUE-022, 025)"]
    end

    subgraph API["Go API :8080 / :8081 (P0×3, P1×10)"]
        API_IDOR["Exam/Paper: 跨教师私有题 IDOR & 总分 20000 溢出 (ISSUE-004, 006)"]
        API_Lock["MySQL 事务: 4 组 AB-BA 死锁 & system_guard 瓶颈 (ISSUE-005, 015)"]
        API_Sec["入口与审计: X-Request-Id 500 / 缺超时与 Body 限额 (ISSUE-013, 018)"]
    end

    subgraph Async["RabbitMQ & Go Worker (P0×3, P1×3)"]
        MQ_Ack["QueueConsumer: 异步派发提前 ACK & Confirm 错位 (ISSUE-003)"]
        SB_Iso["Sandbox: process 无隔离 / isolate Fail-Open / 管道死锁 (ISSUE-001, 002)"]
        WK_Ctx["Orchestrator: 取消态 ctx 上报失败 & SIGTERM 误判 TLE (ISSUE-011)"]
    end

    FE -->|"明文 HTTP / 缺 Nginx 与安全头 (ISSUE-018)"| API
    API -->|"Outbox 缺索引 & 隔离级别退化 (ISSUE-014, 016)"| MQ_Ack
    MQ_Ack --> SB_Iso
    SB_Iso -.->|"同 UID 读取隐藏测试点 & WORKER_SERVICE_TOKEN"| API
```

---

## 5. 分报告导航

| 序号 | 报告名称 | 负责专家 | 缺陷数（P0/P1/P2/P3） | 核心内容摘要 |
| :---: | :--- | :--- | :---: | :--- |
| `00` | [00_文档规范与审计模板.md](./00_文档规范与审计模板.md) | `doc-editor` | — | 目录规范、P0–P3 严重度标准、统一缺陷卡片模板与跨组术语表 |
| `01` | [01_QA测试基线与量化验证报告.md](./01_QA测试基线与量化验证报告.md) | `qa-engineer` | **8**（2/4/2/0） | 前后端全量实测基线、V 字模型 5 级测试盲区、Ch3 P18 六维度量与 PoC 实证 |
| `02` | [02_需求场景域模型与契约审计报告.md](./02_需求场景域模型与契约审计报告.md) | `sys-analyst` | **17**（2/9/6/0） | Ch3 P158 五维评分（69/100）、14 项四方契约差异矩阵、16 实体域模型三问、13 用例验收与双向追溯 |
| `03` | [03_架构完整性与代码审查报告.md](./03_架构完整性与代码审查报告.md) | `architect` | **20**（4/9/5/2） | Sommerville Ch.24 6 类 Inspection 清单、4 组 AB-BA 死锁拓扑、Ch.25 部署与构件复用评估 |
| `04` | [04_安全与可依赖性审计报告.md](./04_安全与可依赖性审计报告.md) | `sec-engineer` | **16**（5/8/3/0） | 6 层纵深防御拓扑、7 项误用用例（MUC-01~07）、沙箱逃逸与越权攻击链 |
| `05` | [05_后端代码自查与缺陷根因报告.md](./05_后端代码自查与缺陷根因报告.md) | `be-dev` | **23**（4/10/7/2） | 79 个 Go/SQL 文件逐域根因分析、并发锁序冲突图、Walkthrough 确认与最小修复方案 |
| `06` | [06_前端代码自查与缺陷根因报告.md](./06_前端代码自查与缺陷根因报告.md) | `fe-dev` | **22**（0/10/9/3） | 69 个前端文件自查、8 项跨端联调对账矩阵、误报排除记录与 Vitest 回归清单 |
| `07` | [07_Wave0-2修复与变更验收报告.md](./07_Wave0-2修复与变更验收报告.md) | `doc-editor` | **Round 2 验收** | Wave 0–2 三路并发修复清单、独立复审拦截的 2 处二次隐患、Round 1 vs 2 量化回归对比与 Wave 3 清单 |
| — | [AUDIT_MASTER_BACKLOG.md](./AUDIT_MASTER_BACKLOG.md) | `doc-editor` | **37**（6/21/8/2） | **CCB 审批与下轮修复总台账**：106 条原始发现去重合并、双向追溯链、Round 2 闭环状态与 Wave 0–3 排期 |

---

## 6. 下轮修复路线图（Wave 0 – Wave 3）

1. **Wave 0（阻断清零，必须优先完成）**：清零全部 **6 项 P0**（`ISSUE-001` ~ `ISSUE-006`）—— 生产镜像接入 `isolate --cg` 并强制 Fail-Closed、修复提前 ACK 与 Confirm 竞态、补齐跨教师私有题 IDOR 校验、重排全局单表锁序消除 4 组死锁、对齐试卷总分上限 `<= 10000`。
2. **Wave 1（后端可靠性、安全纵深与状态机闭环）**：修复 `ISSUE-007` ~ `ISSUE-018`（考试状态机与 `DRAFT` 隔离、`Recover` 与 `/result` 校验、`X-Request-Id` 与 `CompileLog` 边界、连接池隔离级别、`Outbox` 索引与防膨胀、登录限流/改密/防自锁、Nginx 编排与 HTTP 超时）。
3. **Wave 2（前端竞态、安全清理与四方契约对齐）**：修复 `ISSUE-019` ~ `ISSUE-026`、`ISSUE-028` ~ `ISSUE-034`（全局 401 清理、标程隔离存储、`usePolling`/`useSubmission`/`useCodeDraft` 竞态、`SCHEDULED` 取消解锁、`outputLimit` 1MB 对齐与 Mock 全量对齐）。
4. **Wave 3（测试体系补齐与工程化收口）**：修复 `ISSUE-027`、`ISSUE-035` ~ `ISSUE-037`（CI 接入 MySQL+RabbitMQ 自动跑集成测试、补齐后端 Service 与前端核心 Vitest 回归、压力/E2E 测试、清理仓库死代码与产物）。
