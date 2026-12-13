package problem

import (
	"context"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// ProblemFilter 定义公开题库与教师题库分页筛选条件（对应 UC-03、§6.1）。
type ProblemFilter struct {
	Keyword    string
	Difficulty *protocol.Difficulty
	Page       int
	Size       int
}

// ProblemRepository 定义题库与版本持久化窄接口（对应 §4.7、§5.3.3-5.3.5）。
type ProblemRepository interface {
	ListPublic(ctx context.Context, filter ProblemFilter) ([]Problem, int64, error)
	ListPublicSummaries(ctx context.Context, filter ProblemFilter) ([]ProblemSummaryDTO, int64, error)
	ListTeacherSummaries(ctx context.Context, ownerID uint64, isAdmin bool, filter ProblemFilter) ([]ProblemSummaryDTO, int64, error)
	ListReadyVersions(ctx context.Context, ownerID uint64, isAdmin bool) ([]ReadyVersionOptionDTO, error)
	FindOwnerDisplayName(ctx context.Context, ownerID uint64) (string, error)
	FindValidationNote(ctx context.Context, submissionID uint64) (*string, error)

	FindProblemByID(ctx context.Context, problemID uint64) (*Problem, error)
	LockProblemByID(ctx context.Context, tx *sqlx.Tx, problemID uint64) (*Problem, error)
	CreateProblemWithDraft(ctx context.Context, tx *sqlx.Tx, p *Problem, v *ProblemVersion) (problemID uint64, versionID uint64, err error)
	FindLatestVersionByProblemID(ctx context.Context, ext sqlx.QueryerContext, problemID uint64) (*ProblemVersion, error)
	CreateDraftVersionFrom(ctx context.Context, tx *sqlx.Tx, problemID uint64, src *ProblemVersion) (*ProblemVersion, error)
	FindVersionByID(ctx context.Context, versionID uint64) (*ProblemVersion, *Problem, error)
	LockVersionByID(ctx context.Context, tx *sqlx.Tx, versionID uint64) (*ProblemVersion, *Problem, error)
	UpdateDraftVersion(ctx context.Context, tx *sqlx.Tx, v *ProblemVersion, expectedRevision uint32) error
	MarkVersionValidating(ctx context.Context, tx *sqlx.Tx, versionID uint64, contentHash string, validationSubID uint64) error
	MarkVersionReady(ctx context.Context, tx *sqlx.Tx, versionID uint64, expectedContentHash string, readyAt time.Time) (bool, error)
	RevertVersionToDraft(ctx context.Context, tx *sqlx.Tx, versionID uint64) error
	SetCurrentVersion(ctx context.Context, tx *sqlx.Tx, problemID, versionID uint64, visibility protocol.ProblemVisibility) error
	FindTestCaseByOrdinal(ctx context.Context, ext sqlx.QueryerContext, versionID uint64, ordinal uint16) (*TestCase, error)
	UpsertTestCase(ctx context.Context, tx *sqlx.Tx, tc *TestCase) (uint64, error)
	ListTestCasesByVersion(ctx context.Context, ext sqlx.QueryerContext, versionID uint64) ([]TestCase, error)
}

// ValidationEnqueuer 定义触发参考代码校验入队的窄接口，避免 problem 直接依赖 submission 实现（对应 R02、§5.3.4、ISSUE-005）。
type ValidationEnqueuer interface {
	LockQuotaForValidation(ctx context.Context, tx *sqlx.Tx, teacherID uint64) error
	EnqueueValidation(ctx context.Context, tx *sqlx.Tx, teacherID, problemVersionID uint64, language protocol.Language, sourceCode, versionContentHash string) (uint64, error)
}
