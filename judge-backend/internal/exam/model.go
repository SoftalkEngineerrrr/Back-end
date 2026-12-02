package exam

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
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
// FullScore 使用字符串表示 DECIMAL(8,2)，禁止 float64 做内部累加（§4.2）。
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
	AllowedLanguages  string                  `db:"allowed_languages"` // JSON e.g. ["CPP17","C11","PY3","JAVA17"]
	FeedbackPolicy    protocol.FeedbackPolicy `db:"feedback_policy"`
	GradesPublishedAt *time.Time              `db:"grades_published_at"`
	CreatedAt         time.Time               `db:"created_at"`
}

// ParseAllowedLanguages 解析考试允许的语言列表（空或损坏时回退至 CPP17）。
func (e *Exam) ParseAllowedLanguages() []protocol.Language {
	var langs []protocol.Language
	if err := json.Unmarshal([]byte(e.AllowedLanguages), &langs); err != nil || len(langs) == 0 {
		return []protocol.Language{protocol.LangCPP17}
	}
	return langs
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

// FlexibleDecimalScore 同时兼容 JSON 字符串 ("50.00") 与数字 (50 / 50.5)，并转换为精确 DECIMAL(8,2) 字符串。
type FlexibleDecimalScore string

func (f *FlexibleDecimalScore) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		return fmt.Errorf("score is required")
	}
	if strings.HasPrefix(trimmed, "\"") {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		trimmed = strings.TrimSpace(s)
	}
	cents, err := parseStrictScoreCents(trimmed)
	if err != nil || cents <= 0 || cents > 100000 {
		return fmt.Errorf("score must be in (0, 1000]")
	}
	*f = FlexibleDecimalScore(formatCents(cents))
	return nil
}

func parseStrictScoreCents(raw string) (int64, error) {
	if raw == "" || strings.HasPrefix(raw, "-") {
		return 0, fmt.Errorf("invalid score")
	}
	parts := strings.SplitN(raw, ".", 2)
	whole, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || whole < 0 {
		return 0, fmt.Errorf("invalid score whole part")
	}
	var frac int64
	if len(parts) == 2 {
		f := parts[1]
		if len(f) == 0 {
			f = "00"
		} else if len(f) == 1 {
			f += "0"
		} else if len(f) > 2 {
			f = f[:2]
		}
		frac, err = strconv.ParseInt(f, 10, 64)
		if err != nil || frac < 0 {
			return 0, fmt.Errorf("invalid score frac part")
		}
	}
	return whole*100 + frac, nil
}

func centsToDisplayNumber(cents int64) float64 {
	return float64(cents) / 100.0
}

/* ------------------------------------------------------------------ */
/* 对齐前端 judge-front/src/api/types.ts 的完整 DTO 定义               */
/* ------------------------------------------------------------------ */

type PaperItemDetailDTO struct {
	ProblemVersionID string  `json:"problemVersionId"`
	ProblemID        string  `json:"problemId"`
	Title            string  `json:"title"`
	Ordinal          uint16  `json:"ordinal"`
	FullScore        float64 `json:"fullScore"`
	VersionNo        uint32  `json:"versionNo"`
	Ready            bool    `json:"ready"`
}

type PaperSummaryDTO struct {
	ID        string               `json:"id"`
	Title     string               `json:"title"`
	Status    protocol.PaperStatus `json:"status"`
	Revision  uint32               `json:"revision"`
	ItemCount int                  `json:"itemCount"`
	UpdatedAt time.Time            `json:"updatedAt"`
}

type PaperDetailDTO struct {
	PaperSummaryDTO
	Items []PaperItemDetailDTO `json:"items"`
}

type ExamSummaryDTO struct {
	ID          string             `json:"id"`
	Title       string             `json:"title"`
	State       protocol.ExamState `json:"state"`
	StartAt     time.Time          `json:"startAt"`
	EndAt       time.Time          `json:"endAt"`
	PaperTitle  string             `json:"paperTitle"`
	OwnerName   string             `json:"ownerName"`
	MemberCount *int               `json:"memberCount"`
	IsMember    bool               `json:"isMember"`
}

type ExamProblemSummaryDTO struct {
	ProblemID       string              `json:"problemId"`
	Ordinal         uint16              `json:"ordinal"`
	FullScore       float64             `json:"fullScore"`
	Title           string              `json:"title"`
	VersionNo       uint32              `json:"versionNo"`
	Difficulty      protocol.Difficulty `json:"difficulty"`
	SubmissionCount int                 `json:"submissionCount"`
}

type ExamDetailDTO struct {
	ExamSummaryDTO
	ServerTime        time.Time               `json:"serverTime"`
	FeedbackPolicy    protocol.FeedbackPolicy `json:"feedbackPolicy"`
	AllowedLanguages  []protocol.Language     `json:"allowedLanguages"`
	EnvironmentDigest string                  `json:"environmentDigest"`
	MaxScore          float64                 `json:"maxScore"`
	Problems          []ExamProblemSummaryDTO `json:"problems"`
	MyScore           *float64                `json:"myScore"`
	GradesPublishedAt *time.Time              `json:"gradesPublishedAt"`
	Entered           bool                    `json:"entered"`
}

type ExamMemberDTO struct {
	UserID      string     `json:"userId"`
	DisplayName string     `json:"displayName"`
	Username    string     `json:"username"`
	JoinedAt    *time.Time `json:"joinedAt"`
}

type ExamDraftDTO struct {
	ID                string                  `json:"id"`
	Title             string                  `json:"title"`
	PaperID           string                  `json:"paperId"`
	PaperTitle        string                  `json:"paperTitle"`
	State             protocol.ExamState      `json:"state"`
	StartAt           time.Time               `json:"startAt"`
	EndAt             time.Time               `json:"endAt"`
	AllowedLanguages  []protocol.Language     `json:"allowedLanguages"`
	EnvironmentDigest string                  `json:"environmentDigest"`
	FeedbackPolicy    protocol.FeedbackPolicy `json:"feedbackPolicy"`
	Members           []ExamMemberDTO         `json:"members"`
}

type ExamPublishCheckIssue struct {
	Level   string `json:"level"` // "error" | "warn"
	Code    string `json:"code"`
	Message string `json:"message"`
}

type ExamPublishCheckDTO struct {
	OK       bool                    `json:"ok"`
	Problems []ExamPublishCheckIssue `json:"problems"`
}

type GradeBlockerDTO struct {
	SubmissionID string `json:"submissionId"`
	Reason       string `json:"reason"`
}

type StudentGradeRowDTO struct {
	UserID           string     `json:"userId"`
	DisplayName      string     `json:"displayName"`
	Username         string     `json:"username"`
	TotalScore       *float64   `json:"totalScore"`
	SubmittedCount   int        `json:"submittedCount"`
	PendingCount     int        `json:"pendingCount"`
	SystemErrorCount int        `json:"systemErrorCount"`
	JoinedAt         *time.Time `json:"joinedAt"`
}

type ExamGradeSummaryDTO struct {
	ExamID       string               `json:"examId"`
	State        protocol.ExamState   `json:"state"`
	Published    bool                 `json:"published"`
	PublishedAt  *time.Time           `json:"publishedAt"`
	MaxScore     float64              `json:"maxScore"`
	Blockers     []GradeBlockerDTO    `json:"blockers"`
	PendingTasks int64                `json:"pendingTasks"`
	SystemErrors int64                `json:"systemErrors"`
	Rows         []StudentGradeRowDTO `json:"rows"`
}

type GradeItemDTO struct {
	ProblemID    string            `json:"problemId"`
	Title        string            `json:"title"`
	Ordinal      uint16            `json:"ordinal"`
	FullScore    float64           `json:"fullScore"`
	Score        float64           `json:"score"`
	Verdict      *protocol.Verdict `json:"verdict"`
	SubmissionID *string           `json:"submissionId"`
}

type MyGradeDTO struct {
	ExamID      string         `json:"examId"`
	ExamTitle   string         `json:"examTitle"`
	TotalScore  *float64       `json:"totalScore"`
	MaxScore    float64        `json:"maxScore"`
	PublishedAt *time.Time     `json:"publishedAt"`
	Published   bool           `json:"published"`
	Items       []GradeItemDTO `json:"items"`
}

type ExamSampleCase struct {
	Ordinal     uint16 `db:"ordinal"`
	InputKey    string `db:"input_key"`
	ExpectedKey string `db:"expected_key"`
	InputHash   string `db:"input_hash"`
}

// ExamProblemDetail 表示考试试卷中某道固定版本的题目原始投影。
type ExamProblemDetail struct {
	ExamID           uint64               `db:"exam_id"`
	PaperItemID      uint64               `db:"paper_item_id"`
	ProblemID        uint64               `db:"problem_id"`
	ProblemVersionID uint64               `db:"problem_version_id"`
	VersionNo        uint32               `db:"version_no"`
	Title            string               `db:"title"`
	StatementMD      string               `db:"statement_md"`
	Difficulty       protocol.Difficulty  `db:"difficulty"`
	CheckerType      protocol.CheckerType `db:"checker_type"`
	TimeLimitMS      uint32               `db:"time_limit_ms"`
	WallLimitMS      uint32               `db:"wall_limit_ms"`
	MemoryLimitKB    uint32               `db:"memory_limit_kb"`
	OutputLimitBytes uint32               `db:"output_limit_bytes"`
	FullScore        string               `db:"full_score"`
	AllowedLanguages string               `db:"allowed_languages"`
	OwnerName        string               `db:"owner_name"`
	Samples          []ExamSampleCase     `db:"-"`
}

// ExamProblemViewDTO 对齐前端 ProblemDetail（考试上下文）。
type ExamProblemViewDTO struct {
	ID                string                   `json:"id"`
	Title             string                   `json:"title"`
	VersionID         string                   `json:"versionId"`
	VersionNo         uint32                   `json:"versionNo"`
	StatementMarkdown string                   `json:"statementMarkdown"`
	Difficulty        protocol.Difficulty      `json:"difficulty"`
	CheckerType       protocol.CheckerType     `json:"checkerType"`
	Limits            protocol.ExecutionLimits `json:"limits"`
	Samples           []ExamSampleTextDTO      `json:"samples"`
	Language          protocol.Language        `json:"language"`
	Languages         []protocol.Language      `json:"languages"`
	FeedbackPolicy    string                   `json:"feedbackPolicy"`
	HasVisibleCases   bool                     `json:"hasVisibleCases"`
	OwnerName         string                   `json:"ownerName"`
	Organization      string                   `json:"organization"`
	FullScore         *float64                 `json:"fullScore"`
}

type ExamSampleTextDTO struct {
	Ordinal        uint16 `json:"ordinal"`
	Input          string `json:"input"`
	ExpectedOutput string `json:"expectedOutput"`
}

// ItemScore 保留用于向后兼容测试。
type ItemScore struct {
	PaperItemID uint64 `json:"paperItemId,string"`
	Ordinal     uint16 `json:"ordinal"`
	FullScore   string `json:"fullScore"`
	EarnedScore string `json:"earnedScore"`
	Passed      bool   `json:"passed"`
}

type GradeSummaryRow struct {
	UserID     uint64  `json:"userId,string"`
	JoinedAt   *string `json:"joinedAt,omitempty"`
	TotalScore string  `json:"totalScore"`
}
