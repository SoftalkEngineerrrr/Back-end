# `internal/exam` 模块设计与实现报告

## 1. 模块职责与总体架构

`internal/exam` 模块负责在线评测系统中的组卷管理、考试生命周期控制、考生入场与题面隔离，以及客观判题后的成绩汇总与发布。为避免并发请求与跨节点时钟漂移导致的考试状态不一致，模块以数据库 UTC 时间 `UTC_TIMESTAMP(3)` 作为全局唯一时间基准，以持久化状态结合实时时间计算推导有效状态；在试卷发布、成绩聚合等关键写路径上，通过数据库事务、固定顺序行锁以及整数分运算保障数据一致性与精度。

---

## 2. 核心可视化设计

### 2.1 考试生命周期状态图（`stateDiagram-v2`）

```mermaid
stateDiagram-v2
    [*] --> DRAFT: CreateExam 创建草稿
    DRAFT --> SCHEDULED: PublishExam 校验并封存试卷
    DRAFT --> CANCELED: CancelExam 取消草稿

    SCHEDULED --> CANCELED: CancelExam（仅 dbNow < start_at）
    SCHEDULED --> RUNNING: dbNow >= start_at（EffectiveState 实时归一化）
    RUNNING --> GRADING: dbNow >= end_at（EffectiveState 实时归一化）

    GRADING --> CLOSED: PublishGrades 无待测与系统错误并补建缺考记录
    CLOSED --> [*]
    CANCELED --> [*]
```

### 2.2 阅卷汇总与发布成绩流程图（`flowchart TD`）

```mermaid
flowchart TD
    A[教师触发 PublishGrades] --> B[开启事务并锁定 Exam 行]
    B --> C{EffectiveState 是否为 GRADING?}
    C -- 否 --> Z1[返回状态不允许发布错误 409]
    C -- 是 --> D[查询 CountPendingByExam]
    D --> E{待评测数 == 0?}
    E -- 否 --> Z2[阻断发布: 仍有提交待评测]
    E -- 是 --> F[查询 ListSystemErrorIDsByExam]
    F --> G{SYSTEM_ERROR 列表为空?}
    G -- 否 --> Z3[阻断发布: 存在未解决 SYSTEM_ERROR]
    G -- 是 --> H[InsertMissingExamRecords 为缺考考生补建记录]
    H --> I[ListAcceptedRecordItems 查询 active_attempt 为 AC 的题项]
    I --> J[parseScoreCents 转整数分按考生聚合总分]
    J --> K[formatCents 转 DECIMAL 字符串更新 exam_record]
    K --> L[置考试状态为 CLOSED 并写入 audit_log]
    L --> M[提交事务并返回成功]
```

---

## 3. 逐文件与逐函数实现原理

### 3.1 `internal/exam/model.go`
- **`Exam.EffectiveState(dbNow)`**：数据库仅持久化 `DRAFT`、`SCHEDULED`、`RUNNING`、`GRADING`、`CLOSED`、`CANCELED`；运行时根据 `dbNow` 与 `[StartAt, EndAt)` 将过时的 `SCHEDULED` 实时归一化为 `RUNNING` 或 `GRADING`，不依赖定时任务刷新状态（T01、BR-01）。
- **`Exam.IsSubmissionWindowOpen(dbNow)`**：仅当 `EffectiveState(dbNow) == RUNNING` 且 `!dbNow.Before(StartAt) && dbNow.Before(EndAt)`（左闭右开区间）时放行提交。
- **`Exam.CanCancel(dbNow)`**：仅允许 `DRAFT` 或尚未到达 `StartAt` 的 `SCHEDULED` 考试被所属教师取消（T01）。
- **`ValidateExamSchedule(startAt, endAt)`**：校验 `endAt.After(startAt)` 且考试总时长不超过 8 小时（§5.3.8）。

### 3.2 `internal/exam/repository.go` & `mysql/repository.go`
- **`ExamRepository`**：封装试卷乐观锁更新（`WHERE id = ? AND status = 'DRAFT' AND revision = ?`）、考试与试卷锁定、`UpsertExamRecordOnEnter`（`ON DUPLICATE KEY UPDATE joined_at = COALESCE(joined_at, VALUES(joined_at))` 幂等记录首次入场时间）、`InsertMissingExamRecords`（`INSERT IGNORE` 为未入场成员补建 `joined_at=NULL` 记录）及 `CloseExamWithGrades`。
- **`SubmissionQueryRepository`**：通过 `CountPendingByExam`、`ListSystemErrorIDsByExam` 与 `ListAcceptedRecordItems`（强制 `JOIN judge_attempt ja ON ja.id = s.active_attempt_id` 只取有效终态 `AC`）解耦 `exam` 与 `submission` 模块。

### 3.3 `internal/exam/service.go` & `handler.go`
- **`ExamService.PublishExam`**：按固定顺序锁定 `exam -> paper`，校验考试在未来开始、试卷题项去重非空且全部 `READY`、名单非空后封存试卷、置 `SCHEDULED` 并写 `audit_log`（S03）。
- **`ExamService.EnterExam`**：校验名单与已开考状态后幂等创建/复用唯一 `exam_record`（S05）。
- **`GradingService.PreviewGrades` / `PublishGrades` / `GetMyGrade`**：使用 `parseScoreCents` 与 `formatCents` 以 `int64` 整数分（100 = 1.00 分）完成 `DECIMAL(8,2)` 聚合，彻底杜绝浮点误差（§4.2）；`PublishGrades` 阻断存在待评测或 `SYSTEM_ERROR` 的考试发布（BR-13），补建缺考 0 分记录（BR-14），并确保每题满分只计一次（BR-10、BR-15）；`GetMyGrade` 仅在 `CLOSED` 后返回分题明细（UC-09）。
