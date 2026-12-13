package exam

import (
	"context"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// ExamRepository 定义试卷、考试、名单与考试记录持久化窄接口（对应 §4.7、§5.3.6-5.3.10）。
type ExamRepository interface {
	CreatePaper(ctx context.Context, tx *sqlx.Tx, p *Paper) (uint64, error)
	FindPaperByID(ctx context.Context, paperID uint64) (*Paper, error)
	LockPaperByID(ctx context.Context, tx *sqlx.Tx, paperID uint64) (*Paper, error)
	ListPapers(ctx context.Context, ownerID uint64, isAdmin bool, page, size int) ([]PaperSummaryDTO, int64, error)
	ListPaperItemDetails(ctx context.Context, ext sqlx.QueryerContext, paperID uint64) ([]PaperItemDetailDTO, error)
	ReplacePaperItems(ctx context.Context, tx *sqlx.Tx, paperID uint64, expectedRevision uint32, items []PaperItem) error
	VerifyProblemVersionsAccessible(ctx context.Context, ext sqlx.QueryerContext, actorID uint64, isAdmin bool, versionIDs []uint64) error
	ListPaperProblemAudits(ctx context.Context, ext sqlx.QueryerContext, paperID uint64) ([]PaperProblemAudit, error)
	ListPaperItems(ctx context.Context, ext sqlx.QueryerContext, paperID uint64) ([]PaperItem, error)
	CountDistinctProblemsInPaper(ctx context.Context, ext sqlx.QueryerContext, paperID uint64) (total int, distinctProblems int, readyCount int, err error)
	SealPaper(ctx context.Context, tx *sqlx.Tx, paperID uint64, sealedAt time.Time) error

	CreateExam(ctx context.Context, tx *sqlx.Tx, e *Exam) (uint64, error)
	FindExamByID(ctx context.Context, examID uint64) (*Exam, error)
	LockExamByID(ctx context.Context, tx *sqlx.Tx, examID uint64) (*Exam, error)
	ListExamSummariesForUser(ctx context.Context, userID uint64, role protocol.UserRole, teacherOnly bool, dbNow time.Time, page, size int) ([]ExamSummaryDTO, int64, error)
	FindExamMeta(ctx context.Context, examID uint64) (paperTitle string, ownerName string, memberCount int, err error)
	ListExamMembers(ctx context.Context, ext sqlx.QueryerContext, examID uint64) ([]ExamMemberDTO, error)
	ListExamProblemsForViewer(ctx context.Context, examID, userID uint64) ([]ExamProblemSummaryDTO, error)
	VerifyActiveUsersExist(ctx context.Context, ext sqlx.QueryerContext, userIDs []uint64) error
	ReplaceExamMembers(ctx context.Context, tx *sqlx.Tx, examID uint64, userIDs []uint64) error
	CountExamMembers(ctx context.Context, ext sqlx.QueryerContext, examID uint64) (int, error)
	IsExamMember(ctx context.Context, ext sqlx.QueryerContext, examID, userID uint64) (bool, error)
	MarkExamScheduled(ctx context.Context, tx *sqlx.Tx, examID uint64) error
	CancelExam(ctx context.Context, tx *sqlx.Tx, examID uint64) error

	UpsertExamRecordOnEnter(ctx context.Context, tx *sqlx.Tx, examID, userID uint64, joinedAt time.Time) (*ExamRecord, error)
	FindExamRecord(ctx context.Context, ext sqlx.QueryerContext, examID, userID uint64) (*ExamRecord, error)
	FindExamProblemDetail(ctx context.Context, examID, problemID uint64) (*ExamProblemDetail, error)
	InsertMissingExamRecords(ctx context.Context, tx *sqlx.Tx, examID uint64) error
	ListExamRecords(ctx context.Context, ext sqlx.QueryerContext, examID uint64) ([]ExamRecord, error)
	UpdateRecordTotalScore(ctx context.Context, tx *sqlx.Tx, recordID uint64, totalScore string) error
	CloseExamWithGrades(ctx context.Context, tx *sqlx.Tx, examID uint64, publishedAt time.Time) error
}

// SubmissionQueryRepository 定义阅卷汇总所需的提交只读聚合接口，解耦 exam 与 submission 具体实现（对应 §4.7、§5.4）。
type SubmissionQueryRepository interface {
	CountPendingByExam(ctx context.Context, ext sqlx.QueryerContext, examID uint64) (int64, error)
	ListPendingSubmissionIDsByExam(ctx context.Context, ext sqlx.QueryerContext, examID uint64) ([]uint64, error)
	ListSystemErrorIDsByExam(ctx context.Context, ext sqlx.QueryerContext, examID uint64) ([]uint64, error)
	ListAcceptedRecordItems(ctx context.Context, ext sqlx.QueryerContext, examID uint64) ([]AcceptedRecordItem, error)
	ListMemberSubmissionStats(ctx context.Context, ext sqlx.QueryerContext, examID uint64) ([]MemberSubmissionStat, error)
	ListStudentItemVerdicts(ctx context.Context, ext sqlx.QueryerContext, examID, userID uint64) ([]StudentItemVerdict, error)
}

// PaperProblemAudit 用于发布预检与发布考试时一次校验试卷题目归属、可见性、就绪状态与总分上限（ISSUE-004/006/007）。
type PaperProblemAudit struct {
	ProblemVersionID uint64                     `db:"problem_version_id"`
	ProblemID        uint64                     `db:"problem_id"`
	OwnerID          uint64                     `db:"owner_id"`
	Visibility       protocol.ProblemVisibility `db:"visibility"`
	ProblemStatus    protocol.ProblemStatus     `db:"problem_status"`
	VersionStatus    protocol.VersionStatus     `db:"version_status"`
	FullScore        string                     `db:"full_score"`
}

// AcceptedRecordItem 表示某考生在某道试卷题上存在至少一次有效 AC 提交。
type AcceptedRecordItem struct {
	ExamRecordID uint64 `db:"exam_record_id"`
	PaperItemID  uint64 `db:"paper_item_id"`
}

// MemberSubmissionStat 统计单名考生在某场考试中的提交与故障数。
type MemberSubmissionStat struct {
	UserID           uint64 `db:"user_id"`
	SubmittedCount   int    `db:"submitted_count"`
	PendingCount     int    `db:"pending_count"`
	SystemErrorCount int    `db:"system_error_count"`
}

// StudentItemVerdict 汇总考生在某道考试题上的有效最高结果（AC 优先，其次最近一次终态提交）。
type StudentItemVerdict struct {
	PaperItemID  uint64            `db:"paper_item_id"`
	SubmissionID uint64            `db:"submission_id"`
	Verdict      *protocol.Verdict `db:"verdict"`
}
