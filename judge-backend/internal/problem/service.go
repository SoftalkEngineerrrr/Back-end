package problem

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/SoftalkEngineerrrr/Back-end/internal/identity"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/artifact"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/logging"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/mysql"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

const maxTestCaseBytes = 1048576 // 1 MiB（§5.3.5）

// ProblemService 处理公开题库查询与教师草稿版本管理（对应 UC-02、UC-03、R02、R04）。
type ProblemService struct {
	db        *sqlx.DB
	repo      ProblemRepository
	artifacts artifact.Store
	audit     logging.AuditRepository
}

// NewProblemService 构造题目管理服务。
func NewProblemService(db *sqlx.DB, repo ProblemRepository, artifacts artifact.Store, audit logging.AuditRepository) *ProblemService {
	return &ProblemService{
		db:        db,
		repo:      repo,
		artifacts: artifacts,
		audit:     audit,
	}
}

// ListPublic 返回当前已公开且激活的练习题列表（对应 UC-03、BR-07）。
func (s *ProblemService) ListPublic(ctx context.Context, filter ProblemFilter) ([]Problem, int64, error) {
	if filter.Page <= 0 {
		filter.Page = 1
	}
	if filter.Size <= 0 || filter.Size > 100 {
		filter.Size = 20 // 分页默认 20、最大 100（§6.1）
	}
	return s.repo.ListPublic(ctx, filter)
}

// PublicProblemDetail 为学生可见的题目详情，严格剔除隐藏测试点内容与路径（对应 BR-08、§6.1）。
type PublicProblemDetail struct {
	Problem        *Problem
	CurrentVersion *ProblemVersion
	Samples        []TestCase
}

// GetPublic 返回公开题目的当前 READY 题面与公开样例，不返回隐藏测试点（对应 UC-03、BR-08）。
func (s *ProblemService) GetPublic(ctx context.Context, principal *identity.AuthPrincipal, problemID uint64) (*PublicProblemDetail, error) {
	p, err := s.repo.FindProblemByID(ctx, problemID)
	if err != nil {
		return nil, protocol.ErrNotFound
	}
	isOwnerTeacher := principal != nil && principal.Role == protocol.RoleTeacher && p.OwnerID == principal.UserID
	if !isOwnerTeacher && (p.Visibility != protocol.VisibilityPublic || p.Status != protocol.ProblemActive || p.CurrentVersionID == nil) {
		return nil, protocol.ErrNotFound // 统一 404 避免探测（UC-03、S04）
	}
	if p.CurrentVersionID == nil {
		return &PublicProblemDetail{Problem: p}, nil
	}
	v, _, err := s.repo.FindVersionByID(ctx, *p.CurrentVersionID)
	if err != nil {
		return nil, err
	}
	allCases, err := s.repo.ListTestCasesByVersion(ctx, s.db, v.ID)
	if err != nil {
		return nil, err
	}
	samples := make([]TestCase, 0, len(allCases))
	for _, tc := range allCases {
		if tc.IsSample {
			samples = append(samples, tc)
		}
	}
	return &PublicProblemDetail{
		Problem:        p,
		CurrentVersion: v,
		Samples:        samples,
	}, nil
}

// CreateProblem 创建新题目与首个 DRAFT 版本（对应 UC-02、§6.1 POST /teacher/problems）。
func (s *ProblemService) CreateProblem(ctx context.Context, teacher *identity.AuthPrincipal, title, statementMD string, difficulty protocol.Difficulty) (*Problem, *ProblemVersion, error) {
	p := &Problem{
		Title:      title,
		OwnerID:    teacher.UserID,
		Visibility: protocol.VisibilityPrivate,
		Status:     protocol.ProblemActive,
	}
	v := &ProblemVersion{
		VersionNo:        1,
		StatementMD:      statementMD,
		Difficulty:       difficulty,
		Status:           protocol.VersionDraft,
		CheckerType:      protocol.CheckerTokens,
		TimeLimitMS:      1000,
		WallLimitMS:      3000,
		MemoryLimitKB:    262144,
		OutputLimitBytes: 1048576,
	}
	err := mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		pid, vid, err := s.repo.CreateProblemWithDraft(ctx, tx, p, v)
		if err != nil {
			return err
		}
		p.ID = pid
		v.ID = vid
		v.ProblemID = pid
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return p, v, nil
}

// ForkVersion 从既有版本复制新草稿版本，保障 READY 版本不可变（对应 BR-04、§6.1 POST /teacher/problems/{id}/versions）。
func (s *ProblemService) ForkVersion(ctx context.Context, teacher *identity.AuthPrincipal, problemID, sourceVersionID uint64) (*ProblemVersion, error) {
	var created *ProblemVersion
	err := mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		p, err := s.repo.LockProblemByID(ctx, tx, problemID)
		if err != nil {
			return protocol.ErrNotFound
		}
		if p.OwnerID != teacher.UserID {
			return protocol.ErrNotFound
		}
		src, _, err := s.repo.FindVersionByID(ctx, sourceVersionID)
		if err != nil || src.ProblemID != problemID {
			return protocol.ErrNotFound
		}
		created, err = s.repo.CreateDraftVersionFrom(ctx, tx, problemID, src)
		return err
	})
	return created, err
}

// UpdateDraftInput 为编辑草稿版本的请求参数（对应 §6.1 PUT /teacher/problem-versions/{id}）。
type UpdateDraftInput struct {
	Revision         uint32
	StatementMD      string
	Difficulty       protocol.Difficulty
	CheckerType      protocol.CheckerType
	TimeLimitMS      uint32
	WallLimitMS      uint32
	MemoryLimitKB    uint32
	OutputLimitBytes uint32
}

// UpdateDraftVersion 使用乐观锁 revision 更新 DRAFT 版本，拒绝编辑 VALIDATING 或 READY 版本（对应 UC-02、BR-04）。
func (s *ProblemService) UpdateDraftVersion(ctx context.Context, teacher *identity.AuthPrincipal, versionID uint64, in UpdateDraftInput) error {
	return mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		v, p, err := s.repo.LockVersionByID(ctx, tx, versionID)
		if err != nil {
			return protocol.ErrNotFound
		}
		if p.OwnerID != teacher.UserID {
			return protocol.ErrNotFound
		}
		if v.Status != protocol.VersionDraft {
			return fmt.Errorf("%w: only DRAFT version can be edited", protocol.ErrConflict)
		}
		v.StatementMD = in.StatementMD
		v.Difficulty = in.Difficulty
		v.CheckerType = in.CheckerType
		v.TimeLimitMS = in.TimeLimitMS
		v.WallLimitMS = in.WallLimitMS
		v.MemoryLimitKB = in.MemoryLimitKB
		v.OutputLimitBytes = in.OutputLimitBytes
		return s.repo.UpdateDraftVersion(ctx, tx, v, in.Revision)
	})
}

// UploadTestCase 上传单个测试点的输入与期望输出文件，先写临时区再按哈希入只读对象区（对应 §5.3.5、§6.1）。
func (s *ProblemService) UploadTestCase(
	ctx context.Context,
	teacher *identity.AuthPrincipal,
	versionID uint64,
	ordinal uint16,
	isSample bool,
	inputReader, expectedReader io.Reader,
) (*TestCase, error) {
	if ordinal < 1 || ordinal > 10 {
		return nil, fmt.Errorf("%w: ordinal must be 1..10", protocol.ErrValidation)
	}
	inTmp, inBytes, inHash, err := s.artifacts.PutTemp(ctx, inputReader, maxTestCaseBytes)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid input file: %v", protocol.ErrValidation, err)
	}
	expTmp, expBytes, expHash, err := s.artifacts.PutTemp(ctx, expectedReader, maxTestCaseBytes)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid expected file: %v", protocol.ErrValidation, err)
	}
	inKey, err := s.artifacts.CommitFromTemp(ctx, inTmp, inHash)
	if err != nil {
		return nil, err
	}
	expKey, err := s.artifacts.CommitFromTemp(ctx, expTmp, expHash)
	if err != nil {
		return nil, err
	}

	tc := &TestCase{
		ProblemVersionID: versionID,
		Ordinal:          ordinal,
		IsSample:         isSample,
		InputKey:         inKey,
		ExpectedKey:      expKey,
		InputHash:        inHash,
		ExpectedHash:     expHash,
		InputBytes:       uint32(inBytes),
		ExpectedBytes:    uint32(expBytes),
	}

	err = mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		v, p, err := s.repo.LockVersionByID(ctx, tx, versionID)
		if err != nil {
			return protocol.ErrNotFound
		}
		if p.OwnerID != teacher.UserID {
			return protocol.ErrNotFound
		}
		if v.Status != protocol.VersionDraft {
			return fmt.Errorf("%w: cannot modify test cases of non-DRAFT version", protocol.ErrConflict)
		}
		id, err := s.repo.UpsertTestCase(ctx, tx, tc)
		if err != nil {
			return err
		}
		tc.ID = id
		return nil
	})
	if err != nil {
		return nil, err
	}
	return tc, nil
}

// PublishProblem 将本题目某个 READY 版本设为当前公开入口或保留私有（对应 UC-02、§6.1 POST /teacher/problems/{id}/publish）。
func (s *ProblemService) PublishProblem(ctx context.Context, teacher *identity.AuthPrincipal, problemID, versionID uint64, visibility protocol.ProblemVisibility) error {
	return mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		p, err := s.repo.LockProblemByID(ctx, tx, problemID)
		if err != nil {
			return protocol.ErrNotFound
		}
		if p.OwnerID != teacher.UserID {
			return protocol.ErrNotFound
		}
		v, _, err := s.repo.LockVersionByID(ctx, tx, versionID)
		if err != nil || v.ProblemID != problemID {
			return protocol.ErrNotFound
		}
		if v.Status != protocol.VersionReady {
			return fmt.Errorf("%w: only READY version can be published", protocol.ErrConflict)
		}
		if err := s.repo.SetCurrentVersion(ctx, tx, problemID, versionID, visibility); err != nil {
			return err
		}
		return s.audit.Record(ctx, tx, logging.AuditEntry{
			ActorUserID: &teacher.UserID,
			Action:      "PROBLEM_PUBLISHED",
			TargetType:  "problem",
			TargetID:    problemID,
			Detail:      map[string]any{"versionId": versionID, "visibility": visibility},
			RequestID:   logging.RequestIDFromContext(ctx),
		})
	})
}

// ReferenceValidationService 协调草稿版本的参考程序校验入队与结果回写（对应 R02、§4.7、§5.3.4）。
type ReferenceValidationService struct {
	db       *sqlx.DB
	repo     ProblemRepository
	enqueuer ValidationEnqueuer
}

// NewReferenceValidationService 构造参考程序校验服务。
func NewReferenceValidationService(db *sqlx.DB, repo ProblemRepository, enqueuer ValidationEnqueuer) *ReferenceValidationService {
	return &ReferenceValidationService{
		db:       db,
		repo:     repo,
		enqueuer: enqueuer,
	}
}

// ValidateVersion 锁定草稿、计算 content_hash、置为 VALIDATING 并入队 VALIDATION 提交（对应 UC-02、§5.3.4）。
func (s *ReferenceValidationService) ValidateVersion(ctx context.Context, teacher *identity.AuthPrincipal, versionID uint64, language protocol.Language, sourceCode string) (uint64, error) {
	if language != protocol.LangCPP17 {
		return 0, fmt.Errorf("%w: unsupported language", protocol.ErrValidation)
	}
	var submissionID uint64
	err := mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		v, p, err := s.repo.LockVersionByID(ctx, tx, versionID)
		if err != nil {
			return protocol.ErrNotFound
		}
		if p.OwnerID != teacher.UserID {
			return protocol.ErrNotFound
		}
		cases, err := s.repo.ListTestCasesByVersion(ctx, tx, versionID)
		if err != nil {
			return err
		}
		if err := ValidateDraftForPublish(v, cases); err != nil {
			return err
		}
		contentHash := ComputeContentHash(v, cases)
		submissionID, err = s.enqueuer.EnqueueValidation(ctx, tx, teacher.UserID, versionID, language, sourceCode, contentHash)
		if err != nil {
			return err
		}
		return s.repo.MarkVersionValidating(ctx, tx, versionID, contentHash, submissionID)
	})
	return submissionID, err
}

// OnValidationFinished 在 VALIDATION 提交进入终态时回调：AC 且摘要一致则置 READY，否则退回 DRAFT（对应 §5.3.4）。
func (s *ReferenceValidationService) OnValidationFinished(ctx context.Context, tx *sqlx.Tx, versionID uint64, expectedContentHash string, verdict protocol.Verdict, dbNow time.Time) error {
	v, _, err := s.repo.LockVersionByID(ctx, tx, versionID)
	if err != nil {
		return err
	}
	if v.Status != protocol.VersionValidating {
		return nil // 旧校验回报不得改变非 VALIDATING 版本状态（§5.3.4）
	}
	if verdict == protocol.VerdictAC {
		ok, err := s.repo.MarkVersionReady(ctx, tx, versionID, expectedContentHash, dbNow)
		if err != nil {
			return err
		}
		if !ok {
			return s.repo.RevertVersionToDraft(ctx, tx, versionID)
		}
		return nil
	}
	return s.repo.RevertVersionToDraft(ctx, tx, versionID)
}
