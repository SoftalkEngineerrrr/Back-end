package problem

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"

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
	return s.repo.ListPublic(ctx, filter)
}

// ListPublicSummaries 返回对齐前端 ProblemSummary 的公开题库分页列表（支持关键词、难度筛选）。
func (s *ProblemService) ListPublicSummaries(ctx context.Context, filter ProblemFilter) ([]ProblemSummaryDTO, int64, error) {
	return s.repo.ListPublicSummaries(ctx, filter)
}

// ListTeacherProblems 返回教师本人创建的题目列表（管理员可查看全部，对应 GET /teacher/problems）。
func (s *ProblemService) ListTeacherProblems(ctx context.Context, actor *protocol.Principal, filter ProblemFilter) ([]ProblemSummaryDTO, int64, error) {
	return s.repo.ListTeacherSummaries(ctx, actor.UserID, actor.Role == protocol.RoleAdmin, filter)
}

// ListReadyVersions 返回组卷可选的 READY 题目版本列表（对应 GET /teacher/ready-versions）。
func (s *ProblemService) ListReadyVersions(ctx context.Context, actor *protocol.Principal) ([]ReadyVersionOptionDTO, error) {
	return s.repo.ListReadyVersions(ctx, actor.UserID, actor.Role == protocol.RoleAdmin)
}

// PublicProblemDetail 为学生可见的题目详情原始结构（保留供内部/测试使用）。
type PublicProblemDetail struct {
	Problem        *Problem
	CurrentVersion *ProblemVersion
	Samples        []TestCase
}

// GetPublic 返回公开题目的当前 READY 题面与公开样例，不返回隐藏测试点（对应 UC-03、BR-08）。
func (s *ProblemService) GetPublic(ctx context.Context, principal *protocol.Principal, problemID uint64) (*PublicProblemDetail, error) {
	p, err := s.repo.FindProblemByID(ctx, problemID)
	if err != nil {
		if errors.Is(err, protocol.ErrNotFound) {
			return nil, protocol.ErrNotFound
		}
		return nil, fmt.Errorf("find problem: %w", err)
	}
	isOwnerOrAdmin := principal != nil && (principal.Role == protocol.RoleAdmin || (principal.Role == protocol.RoleTeacher && p.OwnerID == principal.UserID))
	if !isOwnerOrAdmin && (p.Visibility != protocol.VisibilityPublic || p.Status != protocol.ProblemActive || p.CurrentVersionID == nil) {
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

// GetPublicDetail 返回对齐前端 ProblemDetail 的公开题面与公开样例原文（隐藏测试点绝不读取或暴露，BR-08）。
func (s *ProblemService) GetPublicDetail(ctx context.Context, principal *protocol.Principal, problemID uint64) (*ProblemDetailDTO, error) {
	raw, err := s.GetPublic(ctx, principal, problemID)
	if err != nil {
		return nil, err
	}
	if raw.CurrentVersion == nil {
		return nil, protocol.ErrNotFound
	}
	ownerName, err := s.repo.FindOwnerDisplayName(ctx, raw.Problem.OwnerID)
	if err != nil && !errors.Is(err, protocol.ErrNotFound) {
		return nil, fmt.Errorf("find owner display name: %w", err)
	}
	samples := make([]SampleCaseDTO, 0, len(raw.Samples))
	for _, tc := range raw.Samples {
		if !tc.IsSample {
			continue
		}
		samples = append(samples, SampleCaseDTO{
			Ordinal:        tc.Ordinal,
			Input:          s.readSampleText(ctx, tc.InputKey),
			ExpectedOutput: s.readSampleText(ctx, tc.ExpectedKey),
		})
	}
	return &ProblemDetailDTO{
		ID:                strconv.FormatUint(raw.Problem.ID, 10),
		Title:             raw.Problem.Title,
		VersionID:         strconv.FormatUint(raw.CurrentVersion.ID, 10),
		VersionNo:         raw.CurrentVersion.VersionNo,
		StatementMarkdown: raw.CurrentVersion.StatementMD,
		Difficulty:        raw.CurrentVersion.Difficulty,
		CheckerType:       raw.CurrentVersion.CheckerType,
		Limits: protocol.ExecutionLimits{
			TimeLimitMS:      raw.CurrentVersion.TimeLimitMS,
			WallLimitMS:      raw.CurrentVersion.WallLimitMS,
			MemoryLimitKB:    raw.CurrentVersion.MemoryLimitKB,
			OutputLimitBytes: raw.CurrentVersion.OutputLimitBytes,
		},
		Samples:         samples,
		Language:        protocol.LangCPP17,
		Languages:       protocol.AllLanguages(),
		FeedbackPolicy:  "FULL",
		HasVisibleCases: len(samples) > 0,
		OwnerName:       ownerName,
		Organization:    protocol.DefaultOrganization,
		FullScore:       nil,
	}, nil
}

func (s *ProblemService) readSampleText(ctx context.Context, key string) string {
	if s.artifacts == nil || key == "" {
		return ""
	}
	rc, err := s.artifacts.Open(ctx, key)
	if err != nil {
		slog.Warn("open sample artifact failed", "objectKey", key, "requestId", logging.RequestIDFromContext(ctx), "error", err)
		return ""
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, 64*1024+4))
	if err != nil {
		slog.Warn("read sample artifact failed", "objectKey", key, "requestId", logging.RequestIDFromContext(ctx), "error", err)
		return ""
	}
	return protocol.TruncateUTF8Bytes(string(b), 64*1024)
}

func canManageProblem(actor *protocol.Principal, p *Problem) bool {
	if actor == nil || p == nil {
		return false
	}
	return actor.Role == protocol.RoleAdmin || p.OwnerID == actor.UserID
}

// GetVersionDraft 读取教师版本草稿详情（对应 GET /teacher/problem-versions/{id}）。
func (s *ProblemService) GetVersionDraft(ctx context.Context, teacher *protocol.Principal, versionID uint64) (*ProblemVersionDraftDTO, error) {
	v, p, err := s.repo.FindVersionByID(ctx, versionID)
	if err != nil {
		if errors.Is(err, protocol.ErrNotFound) {
			return nil, protocol.ErrNotFound
		}
		return nil, fmt.Errorf("find version: %w", err)
	}
	if !canManageProblem(teacher, p) {
		return nil, protocol.ErrNotFound
	}
	return s.buildVersionDraftDTO(ctx, p, v)
}

func (s *ProblemService) buildVersionDraftDTO(ctx context.Context, p *Problem, v *ProblemVersion) (*ProblemVersionDraftDTO, error) {
	cases, err := s.repo.ListTestCasesByVersion(ctx, s.db, v.ID)
	if err != nil {
		return nil, err
	}
	caseDTOs := make([]CaseMetaDTO, 0, len(cases))
	for _, tc := range cases {
		caseDTOs = append(caseDTOs, CaseMetaDTO{
			ID:            strconv.FormatUint(tc.ID, 10),
			Ordinal:       tc.Ordinal,
			IsSample:      tc.IsSample,
			InputBytes:    tc.InputBytes,
			ExpectedBytes: tc.ExpectedBytes,
			InputHash:     tc.InputHash,
			ExpectedHash:  tc.ExpectedHash,
		})
	}
	var valSubID *string
	var valNote *string
	if v.ValidationSubmissionID != nil {
		idStr := strconv.FormatUint(*v.ValidationSubmissionID, 10)
		valSubID = &idStr
		note, err := s.repo.FindValidationNote(ctx, *v.ValidationSubmissionID)
		if err != nil && !errors.Is(err, protocol.ErrNotFound) {
			return nil, fmt.Errorf("find validation note: %w", err)
		}
		valNote = note
	}
	var readyAt *time.Time
	if v.ReadyAt != nil {
		t := v.ReadyAt.UTC()
		readyAt = &t
	}
	return &ProblemVersionDraftDTO{
		ID:                strconv.FormatUint(v.ID, 10),
		ProblemID:         strconv.FormatUint(p.ID, 10),
		ProblemTitle:      p.Title,
		VersionNo:         v.VersionNo,
		Status:            v.Status,
		Revision:          v.Revision,
		StatementMarkdown: v.StatementMD,
		Difficulty:        v.Difficulty,
		CheckerType:       v.CheckerType,
		Limits: protocol.ExecutionLimits{
			TimeLimitMS:      v.TimeLimitMS,
			WallLimitMS:      v.WallLimitMS,
			MemoryLimitKB:    v.MemoryLimitKB,
			OutputLimitBytes: v.OutputLimitBytes,
		},
		Cases:                  caseDTOs,
		ContentHash:            v.ContentHash,
		ValidationSubmissionID: valSubID,
		ValidationNote:         valNote,
		ReadyAt:                readyAt,
	}, nil
}

// CreateProblem 创建新题目与首个 DRAFT 版本（对应 UC-02、§6.1 POST /teacher/problems）。
func (s *ProblemService) CreateProblem(ctx context.Context, teacher *protocol.Principal, title, statementMD string, difficulty protocol.Difficulty) (*Problem, *ProblemVersion, error) {
	return s.CreateProblemWithVisibility(ctx, teacher, title, statementMD, difficulty, protocol.VisibilityPrivate)
}

// CreateProblemWithVisibility 创建题目并允许设置初始可见性（未发布 current_version_id 前仍不出现在公开题库）。
func (s *ProblemService) CreateProblemWithVisibility(ctx context.Context, teacher *protocol.Principal, title, statementMD string, difficulty protocol.Difficulty, visibility protocol.ProblemVisibility) (*Problem, *ProblemVersion, error) {
	trimmedTitle := strings.TrimSpace(title)
	if trimmedTitle == "" || len(trimmedTitle) > 200 {
		return nil, nil, fmt.Errorf("%w: title must be 1..200 bytes", protocol.ErrValidation)
	}
	if strings.TrimSpace(statementMD) == "" || len(statementMD) > 256*1024 {
		return nil, nil, fmt.Errorf("%w: statement_md must be 1..262144 bytes", protocol.ErrValidation)
	}
	if !protocol.IsValidDifficulty(difficulty) {
		return nil, nil, fmt.Errorf("%w: invalid difficulty", protocol.ErrValidation)
	}
	if visibility == "" {
		visibility = protocol.VisibilityPrivate
	}
	if !protocol.IsValidVisibility(visibility) {
		return nil, nil, fmt.Errorf("%w: invalid visibility", protocol.ErrValidation)
	}
	p := &Problem{
		Title:      trimmedTitle,
		OwnerID:    teacher.UserID,
		Visibility: visibility,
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

// ForkVersion 从既有版本复制新草稿版本，保障 READY 版本不可变（sourceVersionID 为 0 时默认取最新版本，对应 BR-04）。
func (s *ProblemService) ForkVersion(ctx context.Context, teacher *protocol.Principal, problemID, sourceVersionID uint64) (*ProblemVersion, error) {
	var created *ProblemVersion
	err := mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		p, err := s.repo.LockProblemByID(ctx, tx, problemID)
		if err != nil {
			if errors.Is(err, protocol.ErrNotFound) {
				return protocol.ErrNotFound
			}
			return fmt.Errorf("lock problem: %w", err)
		}
		if !canManageProblem(teacher, p) {
			return protocol.ErrNotFound
		}
		var src *ProblemVersion
		if sourceVersionID == 0 {
			src, err = s.repo.FindLatestVersionByProblemID(ctx, tx, problemID)
			if err != nil {
				if errors.Is(err, protocol.ErrNotFound) {
					return protocol.ErrNotFound
				}
				return fmt.Errorf("find latest version: %w", err)
			}
		} else {
			src, _, err = s.repo.FindVersionByID(ctx, sourceVersionID)
			if err != nil {
				if errors.Is(err, protocol.ErrNotFound) {
					return protocol.ErrNotFound
				}
				return fmt.Errorf("find source version: %w", err)
			}
			if src.ProblemID != problemID {
				return protocol.ErrNotFound
			}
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
func (s *ProblemService) UpdateDraftVersion(ctx context.Context, teacher *protocol.Principal, versionID uint64, in UpdateDraftInput) error {
	if strings.TrimSpace(in.StatementMD) == "" || len(in.StatementMD) > 256*1024 {
		return fmt.Errorf("%w: statement_md must be 1..262144 bytes", protocol.ErrValidation)
	}
	if !protocol.IsValidDifficulty(in.Difficulty) {
		return fmt.Errorf("%w: invalid difficulty", protocol.ErrValidation)
	}
	if !protocol.IsValidCheckerType(in.CheckerType) {
		return fmt.Errorf("%w: invalid checkerType", protocol.ErrValidation)
	}
	if in.TimeLimitMS < 100 || in.TimeLimitMS > 3000 || in.WallLimitMS < in.TimeLimitMS || in.WallLimitMS > 5000 {
		return fmt.Errorf("%w: invalid time/wall limits", protocol.ErrValidation)
	}
	if in.MemoryLimitKB < 65536 || in.MemoryLimitKB > 262144 || in.OutputLimitBytes < 1024 || in.OutputLimitBytes > 1048576 {
		return fmt.Errorf("%w: invalid memory/output limits", protocol.ErrValidation)
	}
	return mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		v, p, err := s.repo.LockVersionByID(ctx, tx, versionID)
		if err != nil {
			if errors.Is(err, protocol.ErrNotFound) {
				return protocol.ErrNotFound
			}
			return fmt.Errorf("lock version: %w", err)
		}
		if !canManageProblem(teacher, p) {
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

func (s *ProblemService) precheckDraftEditable(ctx context.Context, teacher *protocol.Principal, versionID uint64) error {
	v, p, err := s.repo.FindVersionByID(ctx, versionID)
	if err != nil {
		if errors.Is(err, protocol.ErrNotFound) {
			return protocol.ErrNotFound
		}
		return fmt.Errorf("find version: %w", err)
	}
	if !canManageProblem(teacher, p) {
		return protocol.ErrNotFound
	}
	if v.Status != protocol.VersionDraft {
		return fmt.Errorf("%w: cannot modify test cases of non-DRAFT version", protocol.ErrConflict)
	}
	return nil
}

// UploadTestCase 上传单个测试点的输入与期望输出文件，先执行权限与 DRAFT 预检再写临时区，并在事务内提交（对应 §5.3.5、§6.1、ISSUE-012）。
func (s *ProblemService) UploadTestCase(
	ctx context.Context,
	teacher *protocol.Principal,
	versionID uint64,
	ordinal uint16,
	isSample bool,
	inputReader, expectedReader io.Reader,
) (*TestCase, error) {
	if ordinal < 1 || ordinal > 10 {
		return nil, fmt.Errorf("%w: ordinal must be 1..10", protocol.ErrValidation)
	}
	if err := s.precheckDraftEditable(ctx, teacher, versionID); err != nil {
		return nil, err
	}
	inTmp, inBytes, inHash, err := s.artifacts.PutTemp(ctx, inputReader, maxTestCaseBytes)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid input file: %v", protocol.ErrValidation, err)
	}
	inCommitted := false
	defer func() {
		if !inCommitted {
			_ = s.artifacts.DeleteTemp(ctx, inTmp)
		}
	}()
	expTmp, expBytes, expHash, err := s.artifacts.PutTemp(ctx, expectedReader, maxTestCaseBytes)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid expected file: %v", protocol.ErrValidation, err)
	}
	expCommitted := false
	defer func() {
		if !expCommitted {
			_ = s.artifacts.DeleteTemp(ctx, expTmp)
		}
	}()

	tc := &TestCase{
		ProblemVersionID: versionID,
		Ordinal:          ordinal,
		IsSample:         isSample,
		InputHash:        inHash,
		ExpectedHash:     expHash,
		InputBytes:       uint32(inBytes),
		ExpectedBytes:    uint32(expBytes),
	}

	err = mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		v, p, err := s.repo.LockVersionByID(ctx, tx, versionID)
		if err != nil {
			if errors.Is(err, protocol.ErrNotFound) {
				return protocol.ErrNotFound
			}
			return fmt.Errorf("lock version: %w", err)
		}
		if !canManageProblem(teacher, p) {
			return protocol.ErrNotFound
		}
		if v.Status != protocol.VersionDraft {
			return fmt.Errorf("%w: cannot modify test cases of non-DRAFT version", protocol.ErrConflict)
		}
		inKey, err := s.artifacts.CommitFromTemp(ctx, inTmp, inHash)
		if err != nil {
			return err
		}
		inCommitted = true
		expKey, err := s.artifacts.CommitFromTemp(ctx, expTmp, expHash)
		if err != nil {
			return err
		}
		expCommitted = true
		tc.InputKey = inKey
		tc.ExpectedKey = expKey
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

// UploadTestCaseSide 支持前端按 input / expected 单侧增量上传测试点内容（先做权限/DRAFT 预检再落盘，ISSUE-012）。
func (s *ProblemService) UploadTestCaseSide(
	ctx context.Context,
	teacher *protocol.Principal,
	versionID uint64,
	ordinal uint16,
	isSample bool,
	kind protocol.ArtifactKind,
	content string,
) (*TestCase, error) {
	if ordinal < 1 || ordinal > 10 {
		return nil, fmt.Errorf("%w: ordinal must be 1..10", protocol.ErrValidation)
	}
	if kind != protocol.ArtifactInput && kind != protocol.ArtifactExpected {
		return nil, fmt.Errorf("%w: kind must be input or expected", protocol.ErrValidation)
	}
	if err := s.precheckDraftEditable(ctx, teacher, versionID); err != nil {
		return nil, err
	}
	tmpPath, nBytes, sumHash, err := s.artifacts.PutTemp(ctx, strings.NewReader(content), maxTestCaseBytes)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid case payload: %v", protocol.ErrValidation, err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = s.artifacts.DeleteTemp(ctx, tmpPath)
		}
	}()

	var saved *TestCase
	err = mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		v, p, err := s.repo.LockVersionByID(ctx, tx, versionID)
		if err != nil {
			if errors.Is(err, protocol.ErrNotFound) {
				return protocol.ErrNotFound
			}
			return fmt.Errorf("lock version: %w", err)
		}
		if !canManageProblem(teacher, p) {
			return protocol.ErrNotFound
		}
		if v.Status != protocol.VersionDraft {
			return fmt.Errorf("%w: cannot modify test cases of non-DRAFT version", protocol.ErrConflict)
		}
		objKey, err := s.artifacts.CommitFromTemp(ctx, tmpPath, sumHash)
		if err != nil {
			return err
		}
		committed = true
		tc, findErr := s.repo.FindTestCaseByOrdinal(ctx, tx, versionID, ordinal)
		if findErr != nil {
			if !errors.Is(findErr, protocol.ErrNotFound) {
				return findErr
			}
			emptyTmp, _, emptyHash, err := s.artifacts.PutTemp(ctx, strings.NewReader(""), maxTestCaseBytes)
			if err != nil {
				return err
			}
			emptyKey, err := s.artifacts.CommitFromTemp(ctx, emptyTmp, emptyHash)
			if err != nil {
				_ = s.artifacts.DeleteTemp(ctx, emptyTmp)
				return err
			}
			tc = &TestCase{
				ProblemVersionID: versionID,
				Ordinal:          ordinal,
				IsSample:         isSample,
				InputKey:         emptyKey,
				ExpectedKey:      emptyKey,
				InputHash:        emptyHash,
				ExpectedHash:     emptyHash,
				InputBytes:       0,
				ExpectedBytes:    0,
			}
		}
		tc.IsSample = isSample
		if kind == protocol.ArtifactInput {
			tc.InputKey = objKey
			tc.InputHash = sumHash
			tc.InputBytes = uint32(nBytes)
		} else {
			tc.ExpectedKey = objKey
			tc.ExpectedHash = sumHash
			tc.ExpectedBytes = uint32(nBytes)
		}
		id, err := s.repo.UpsertTestCase(ctx, tx, tc)
		if err != nil {
			return err
		}
		tc.ID = id
		saved = tc
		return nil
	})
	return saved, err
}

// PublishProblem 将本题目某个 READY 版本设为当前公开入口或保留私有（对应 UC-02、§6.1 POST /teacher/problems/{id}/publish）。
func (s *ProblemService) PublishProblem(ctx context.Context, teacher *protocol.Principal, problemID, versionID uint64, visibility protocol.ProblemVisibility) error {
	if !protocol.IsValidVisibility(visibility) {
		return fmt.Errorf("%w: invalid visibility", protocol.ErrValidation)
	}
	return mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		p, err := s.repo.LockProblemByID(ctx, tx, problemID)
		if err != nil {
			if errors.Is(err, protocol.ErrNotFound) {
				return protocol.ErrNotFound
			}
			return fmt.Errorf("lock problem: %w", err)
		}
		if !canManageProblem(teacher, p) {
			return protocol.ErrNotFound
		}
		v, _, err := s.repo.LockVersionByID(ctx, tx, versionID)
		if err != nil {
			if errors.Is(err, protocol.ErrNotFound) {
				return protocol.ErrNotFound
			}
			return fmt.Errorf("lock version: %w", err)
		}
		if v.ProblemID != problemID {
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

// ValidateVersion 严格按全局锁序 system_guard -> app_user -> problem -> problem_version 锁定并入队 VALIDATION 提交（对应 UC-02、§5.3.4、ISSUE-005）。
func (s *ReferenceValidationService) ValidateVersion(ctx context.Context, teacher *protocol.Principal, versionID uint64, language protocol.Language, sourceCode string) (uint64, error) {
	if language == "" {
		language = protocol.LangCPP17
	}
	if !protocol.IsSupportedLanguage(language) {
		return 0, fmt.Errorf("%w: unsupported language", protocol.ErrValidation)
	}
	if len(sourceCode) == 0 || len(sourceCode) > protocol.MaxSourceCodeBytes || strings.TrimSpace(sourceCode) == "" {
		return 0, fmt.Errorf("%w: reference sourceCode must be 1..%d bytes", protocol.ErrValidation, protocol.MaxSourceCodeBytes)
	}
	var submissionID uint64
	err := mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		// 严格遵循全局锁序：先锁 system_guard -> app_user，再锁 problem -> problem_version（消除与 Submit 的 AB-BA 死锁，ISSUE-005）
		if err := s.enqueuer.LockQuotaForValidation(ctx, tx, teacher.UserID); err != nil {
			return err
		}
		v, p, err := s.repo.LockVersionByID(ctx, tx, versionID)
		if err != nil {
			if errors.Is(err, protocol.ErrNotFound) {
				return protocol.ErrNotFound
			}
			return fmt.Errorf("lock version: %w", err)
		}
		if !canManageProblem(teacher, p) {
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

// OnValidationFinished 在 VALIDATION 提交进入终态时回调：严格核对 validation_submission_id 与 content_hash，旧回调幂等忽略（对应 §5.3.4、ISSUE-009）。
func (s *ReferenceValidationService) OnValidationFinished(ctx context.Context, tx *sqlx.Tx, versionID, submissionID uint64, expectedContentHash string, verdict protocol.Verdict, dbNow time.Time) error {
	v, _, err := s.repo.LockVersionByID(ctx, tx, versionID)
	if err != nil {
		return err
	}
	if v.Status != protocol.VersionValidating {
		return nil // 旧校验回报不得改变非 VALIDATING 版本状态（§5.3.4）
	}
	if v.ValidationSubmissionID == nil || *v.ValidationSubmissionID != submissionID {
		return nil // 非当前关联校验提交，幂等忽略（ISSUE-009）
	}
	if v.ContentHash == nil || *v.ContentHash != expectedContentHash {
		return nil // 内容摘要不匹配，属过期回调，不得误将新校验退回 DRAFT（ISSUE-009）
	}
	if verdict == protocol.VerdictAC {
		_, err := s.repo.MarkVersionReady(ctx, tx, versionID, expectedContentHash, dbNow)
		return err
	}
	return s.repo.RevertVersionToDraft(ctx, tx, versionID)
}
