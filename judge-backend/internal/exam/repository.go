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
	LockPaperByID(ctx context.Context, tx *sqlx.Tx, paperID uint64) (*Paper, error)
	ReplacePaperItems(ctx context.Context, tx *sqlx.Tx, paperID uint64, expectedRevision uint32, items []PaperItem) error
	ListPaperItems(ctx context.Context, ext sqlx.QueryerContext, paperID uint64) ([]PaperItem, error)
	CountDistinctProblemsInPaper(ctx context.Context, tx *sqlx.Tx, paperID uint64) (total int, distinctProblems int, readyCount int, err error)
	SealPaper(ctx context.Context, tx *sqlx.Tx, paperID uint64, sealedAt time.Time) error

	CreateExam(ctx context.Context, tx *sqlx.Tx, e *Exam) (uint64, error)
	FindExamByID(ctx context.Context, examID uint64) (*Exam, error)
	LockExamByID(ctx context.Context, tx *sqlx.Tx, examID uint64) (*Exam, error)
	ListExamsForUser(ctx context.Context, userID uint64, role protocol.UserRole) ([]Exam, error)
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
	ListSystemErrorIDsByExam(ctx context.Context, ext sqlx.QueryerContext, examID uint64) ([]uint64, error)
	// ListAcceptedRecordItems 返回某场考试下所有终态为 AC 的 (exam_record_id, paper_item_id) 集合（基于 active_attempt 有效结果，对应 BR-10、BR-15）。
	ListAcceptedRecordItems(ctx context.Context, ext sqlx.QueryerContext, examID uint64) ([]AcceptedRecordItem, error)
}

// AcceptedRecordItem 表示某考生在某道试卷题上存在至少一次有效 AC 提交。
type AcceptedRecordItem struct {
	ExamRecordID uint64 `db:"exam_record_id"`
	PaperItemID  uint64 `db:"paper_item_id"`
}
