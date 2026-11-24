package exam

import (
	"fmt"
	"time"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// Paper 对应领域模型 Paper 与数据表 paper（§3.6、§5.3.6）。
type Paper struct {
	ID        uint64               `db:"id"`
	OwnerID   uint64               `db:"owner_id"`
	Title     string               `db:"title"`
	Status    protocol.PaperStatus `db:"status"`
	Revision  uint32               `db:"revision"`
	CreatedAt time.Time            `db:"created_at"`
	SealedAt  *time.Time           `db:"sealed_at"`
}

// PaperItem 对应领域模型 PaperItem 与数据表 paper_item（§3.6、§5.3.7）。
// FullScore 使用字符串表示 DECIMAL(8,2)，禁止 float64（§4.2）。
type PaperItem struct {
	ID               uint64 `db:"id"`
	PaperID          uint64 `db:"paper_id"`
	ProblemVersionID uint64 `db:"problem_version_id"`
	Ordinal          uint16 `db:"ordinal"`
	FullScore        string `db:"full_score"`
	FullScoreCents   int64  `db:"-"` // 领域整数分计算辅助（单位：分，100 = 1.00 分）
}

// Exam 对应领域模型 Exam 与数据表 exam（§3.6、§5.3.8）。
type Exam struct {
	ID                uint64                  `db:"id"`
	OwnerID           uint64                  `db:"owner_id"`
	PaperID           uint64                  `db:"paper_id"`
	Title             string                  `db:"title"`
	State             protocol.ExamState      `db:"state"`
	StartAt           time.Time               `db:"start_at"`
	EndAt             time.Time               `db:"end_at"`
	EnvironmentDigest string                  `db:"environment_digest"`
	AllowedLanguages  string                  `db:"allowed_languages"` // JSON e.g. ["CPP17"]
	FeedbackPolicy    protocol.FeedbackPolicy `db:"feedback_policy"`
	GradesPublishedAt *time.Time              `db:"grades_published_at"`
	CreatedAt         time.Time               `db:"created_at"`
}

// ExamMember 对应领域模型 ExamMember 与数据表 exam_member（§3.6、§5.3.9）。
type ExamMember struct {
	ID        uint64    `db:"id"`
	ExamID    uint64    `db:"exam_id"`
	UserID    uint64    `db:"user_id"`
	CreatedAt time.Time `db:"created_at"`
}

// ExamRecord 对应领域模型 ExamRecord 与数据表 exam_record（§3.6、§5.3.10）。
type ExamRecord struct {
	ID         uint64     `db:"id"`
	ExamID     uint64     `db:"exam_id"`
	UserID     uint64     `db:"user_id"`
	JoinedAt   *time.Time `db:"joined_at"`
	TotalScore *string    `db:"total_score"` // DECIMAL(8,2) 字符串
	CreatedAt  time.Time  `db:"created_at"`
}

// EffectiveState 按数据库 UTC 时间归一化考试状态（对应 T01 考试状态图、BR-01）。
// 只要已发布且在有效时间内，将过时 SCHEDULED 归一化为 RUNNING；超过 end_at 归一化为 GRADING。
func (e *Exam) EffectiveState(dbNow time.Time) protocol.ExamState {
	if e.State == protocol.ExamScheduled {
		if !dbNow.Before(e.EndAt) {
			return protocol.ExamGrading
		}
		if !dbNow.Before(e.StartAt) {
			return protocol.ExamRunning
		}
	}
	if e.State == protocol.ExamRunning && !dbNow.Before(e.EndAt) {
		return protocol.ExamGrading
	}
	return e.State
}

// IsSubmissionWindowOpen 校验数据库时间是否处于 [start_at, end_at) 区间且考试已发布（对应 BR-01）。
func (e *Exam) IsSubmissionWindowOpen(dbNow time.Time) bool {
	eff := e.EffectiveState(dbNow)
	return eff == protocol.ExamRunning && !dbNow.Before(e.StartAt) && dbNow.Before(e.EndAt)
}

// CanCancel 判断考试是否可被所属教师取消（对应 T01：仅 DRAFT 或尚未开始的 SCHEDULED）。
func (e *Exam) CanCancel(dbNow time.Time) bool {
	if e.State == protocol.ExamDraft {
		return true
	}
	if e.State == protocol.ExamScheduled && dbNow.Before(e.StartAt) {
		return true
	}
	return false
}

// ValidateExamSchedule 校验考试时间窗口合法性（结束时间晚于开始时间且总时长 <= 8 小时，对应 §5.3.8）。
func ValidateExamSchedule(startAt, endAt time.Time) error {
	if !endAt.After(startAt) {
		return fmt.Errorf("%w: end_at must be after start_at", protocol.ErrValidation)
	}
	if endAt.Sub(startAt) > 8*time.Hour {
		return fmt.Errorf("%w: exam duration must not exceed 8 hours", protocol.ErrValidation)
	}
	return nil
}

// ItemScore 表示某考生某题目的聚合得分（对应 UC-08、UC-09、BR-10、BR-15）。
type ItemScore struct {
	PaperItemID uint64 `json:"paperItemId,string"`
	Ordinal     uint16 `json:"ordinal"`
	FullScore   string `json:"fullScore"`
	EarnedScore string `json:"earnedScore"`
	Passed      bool   `json:"passed"`
}

// StudentGradeView 为考生查看本人成绩的 DTO（对应 UC-09）。
type StudentGradeView struct {
	ExamID            uint64      `json:"examId,string"`
	Published         bool        `json:"published"`
	TotalScore        *string     `json:"totalScore,omitempty"`
	GradesPublishedAt *time.Time  `json:"gradesPublishedAt,omitempty"`
	Items             []ItemScore `json:"items,omitempty"`
}

// GradeSummaryRow 为教师成绩汇总中的单名考生记录（对应 UC-08、BR-14）。
type GradeSummaryRow struct {
	UserID     uint64  `json:"userId,string"`
	JoinedAt   *string `json:"joinedAt,omitempty"`
	TotalScore string  `json:"totalScore"`
}

// ExamGradePreview 为教师阅卷汇总响应（对应 UC-08、§6.1 GET /teacher/exams/{id}/grades）。
type ExamGradePreview struct {
	ExamID            uint64             `json:"examId,string"`
	State             protocol.ExamState `json:"state"`
	PendingCount      int64              `json:"pendingCount"`
	SystemErrorCount  int64              `json:"systemErrorCount"`
	SystemErrorSubIDs []uint64           `json:"systemErrorSubmissionIds"`
	Rows              []GradeSummaryRow  `json:"rows"`
}

// ExamSampleCase 表示考试题面中的公开样例（不含隐藏测试点，对应 BR-08）。
type ExamSampleCase struct {
	Ordinal   uint16 `json:"ordinal" db:"ordinal"`
	InputHash string `json:"inputHash" db:"input_hash"`
}

// ExamProblemDetail 表示考试试卷中某道固定版本的题目详情（对应 §6.1 GET /exams/{id}/problems/{problemId}）。
type ExamProblemDetail struct {
	ExamID           uint64               `json:"examId,string" db:"exam_id"`
	PaperItemID      uint64               `json:"paperItemId,string" db:"paper_item_id"`
	ProblemID        uint64               `json:"problemId,string" db:"problem_id"`
	ProblemVersionID uint64               `json:"problemVersionId,string" db:"problem_version_id"`
	Title            string               `json:"title" db:"title"`
	StatementMD      string               `json:"statementMd" db:"statement_md"`
	CheckerType      protocol.CheckerType `json:"checkerType" db:"checker_type"`
	TimeLimitMS      uint32               `json:"timeLimitMs" db:"time_limit_ms"`
	WallLimitMS      uint32               `json:"wallLimitMs" db:"wall_limit_ms"`
	MemoryLimitKB    uint32               `json:"memoryLimitKb" db:"memory_limit_kb"`
	OutputLimitBytes uint32               `json:"outputLimitBytes" db:"output_limit_bytes"`
	FullScore        string               `json:"fullScore" db:"full_score"`
	Samples          []ExamSampleCase     `json:"samples" db:"-"`
}
