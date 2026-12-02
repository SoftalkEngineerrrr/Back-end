package exam

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/SoftalkEngineerrrr/Back-end/internal/identity"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/artifact"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/logging"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/mysql"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// ExamService 协调组卷、发布考试、名单锁定与考生进入考试（对应 UC-06、UC-07、R05、S03、S05）。
type ExamService struct {
	db                 *sqlx.DB
	repo               ExamRepository
	artifacts          artifact.Store
	audit              logging.AuditRepository
	trustedEnvDigest   string
	defaultAllowedLang string
}

// NewExamService 构造考试管理服务。
func NewExamService(db *sqlx.DB, repo ExamRepository, artifacts artifact.Store, audit logging.AuditRepository, trustedEnvDigest string) *ExamService {
	return &ExamService{
		db:                 db,
		repo:               repo,
		artifacts:          artifacts,
		audit:              audit,
		trustedEnvDigest:   trustedEnvDigest,
		defaultAllowedLang: `["CPP17","C11","PY3","JAVA17"]`,
	}
}

func canManageExamOwner(actor *identity.AuthPrincipal, ownerID uint64) bool {
	if actor == nil {
		return false
	}
	return actor.Role == protocol.RoleAdmin || actor.UserID == ownerID
}

func normalizeExamPage(page, size int) (int, int) {
	if page <= 0 {
		page = 1
	}
	if size <= 0 || size > 100 {
		size = 20
	}
	return page, size
}

// ListPapers 返回教师本人的试卷分页列表（对应 GET /teacher/papers）。
func (s *ExamService) ListPapers(ctx context.Context, actor *identity.AuthPrincipal, page, size int) ([]PaperSummaryDTO, int64, error) {
	page, size = normalizeExamPage(page, size)
	return s.repo.ListPapers(ctx, actor.UserID, actor.Role == protocol.RoleAdmin, page, size)
}

// GetPaperDetail 返回试卷详情及题项列表（对应 GET /teacher/papers/{id}）。
func (s *ExamService) GetPaperDetail(ctx context.Context, actor *identity.AuthPrincipal, paperID uint64) (*PaperDetailDTO, error) {
	p, err := s.repo.FindPaperByID(ctx, paperID)
	if err != nil || !canManageExamOwner(actor, p.OwnerID) {
		return nil, protocol.ErrNotFound
	}
	items, err := s.repo.ListPaperItemDetails(ctx, s.db, paperID)
	if err != nil {
		return nil, err
	}
	updatedAt := p.CreatedAt
	if p.SealedAt != nil {
		updatedAt = *p.SealedAt
	}
	return &PaperDetailDTO{
		PaperSummaryDTO: PaperSummaryDTO{
			ID:        strconv.FormatUint(p.ID, 10),
			Title:     p.Title,
			Status:    p.Status,
			Revision:  p.Revision,
			ItemCount: len(items),
			UpdatedAt: updatedAt.UTC(),
		},
		Items: items,
	}, nil
}

// CreatePaper 创建草稿试卷（对应 UC-06、§6.1 POST /teacher/papers）。
func (s *ExamService) CreatePaper(ctx context.Context, teacher *identity.AuthPrincipal, title string) (*Paper, error) {
	if strings.TrimSpace(title) == "" || len(title) > 200 {
		return nil, fmt.Errorf("%w: invalid paper title", protocol.ErrValidation)
	}
	p := &Paper{
		OwnerID: teacher.UserID,
		Title:   title,
		Status:  protocol.PaperDraft,
	}
	err := mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		id, err := s.repo.CreatePaper(ctx, tx, p)
		if err != nil {
			return err
		}
		p.ID = id
		return nil
	})
	return p, err
}

// UpdatePaperItems 整体替换草稿试卷题项，使用乐观锁 revision 校验（对应 §5.3.6-5.3.7、§6.1 PUT /teacher/papers/{id}/items）。
func (s *ExamService) UpdatePaperItems(ctx context.Context, teacher *identity.AuthPrincipal, paperID uint64, expectedRevision uint32, items []PaperItem) error {
	if len(items) == 0 || len(items) > 20 {
		return fmt.Errorf("%w: paper items must be 1..20", protocol.ErrValidation)
	}
	return mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		p, err := s.repo.LockPaperByID(ctx, tx, paperID)
		if err != nil || !canManageExamOwner(teacher, p.OwnerID) {
			return protocol.ErrNotFound
		}
		if p.Status != protocol.PaperDraft {
			return fmt.Errorf("%w: sealed paper cannot be modified", protocol.ErrConflict)
		}
		return s.repo.ReplacePaperItems(ctx, tx, paperID, expectedRevision, items)
	})
}

// CreateExam 创建草稿考试并绑定自己的试卷与受信任编译环境摘要（对应 UC-06、§6.1 POST /teacher/exams）。
func (s *ExamService) CreateExam(ctx context.Context, teacher *identity.AuthPrincipal, paperID uint64, title string, startAt, endAt time.Time) (*Exam, error) {
	if err := ValidateExamSchedule(startAt, endAt); err != nil {
		return nil, err
	}
	e := &Exam{
		OwnerID:           teacher.UserID,
		PaperID:           paperID,
		Title:             title,
		State:             protocol.ExamDraft,
		StartAt:           startAt.UTC(),
		EndAt:             endAt.UTC(),
		EnvironmentDigest: s.trustedEnvDigest,
		AllowedLanguages:  s.defaultAllowedLang,
		FeedbackPolicy:    protocol.FeedbackVerdictOnly,
	}
	err := mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		p, err := s.repo.LockPaperByID(ctx, tx, paperID)
		if err != nil || !canManageExamOwner(teacher, p.OwnerID) {
			return protocol.ErrNotFound
		}
		id, err := s.repo.CreateExam(ctx, tx, e)
		if err != nil {
			return err
		}
		e.ID = id
		return nil
	})
	return e, err
}

// GetExamDraft 返回教师管理考试详情与名单（对应 GET /teacher/exams/{id}）。
func (s *ExamService) GetExamDraft(ctx context.Context, actor *identity.AuthPrincipal, examID uint64) (*ExamDraftDTO, error) {
	dbNow, err := mysql.NowUTC(ctx, s.db)
	if err != nil {
		return nil, err
	}
	e, err := s.repo.FindExamByID(ctx, examID)
	if err != nil || !canManageExamOwner(actor, e.OwnerID) {
		return nil, protocol.ErrNotFound
	}
	paperTitle, _, _, err := s.repo.FindExamMeta(ctx, examID)
	if err != nil {
		return nil, err
	}
	members, err := s.repo.ListExamMembers(ctx, s.db, examID)
	if err != nil {
		return nil, err
	}
	return &ExamDraftDTO{
		ID:                strconv.FormatUint(e.ID, 10),
		Title:             e.Title,
		PaperID:           strconv.FormatUint(e.PaperID, 10),
		PaperTitle:        paperTitle,
		State:             e.EffectiveState(dbNow),
		StartAt:           e.StartAt.UTC(),
		EndAt:             e.EndAt.UTC(),
		AllowedLanguages:  e.ParseAllowedLanguages(),
		EnvironmentDigest: e.EnvironmentDigest,
		FeedbackPolicy:    e.FeedbackPolicy,
		Members:           members,
	}, nil
}

// CheckExamPublish 执行考试发布前预检并返回阻塞项/警告清单（对应 GET /teacher/exams/{id}/publish-check）。
func (s *ExamService) CheckExamPublish(ctx context.Context, actor *identity.AuthPrincipal, examID uint64) (*ExamPublishCheckDTO, error) {
	dbNow, err := mysql.NowUTC(ctx, s.db)
	if err != nil {
		return nil, err
	}
	e, err := s.repo.FindExamByID(ctx, examID)
	if err != nil || !canManageExamOwner(actor, e.OwnerID) {
		return nil, protocol.ErrNotFound
	}
	issues := make([]ExamPublishCheckIssue, 0)
	if e.State != protocol.ExamDraft {
		issues = append(issues, ExamPublishCheckIssue{
			Level:   "error",
			Code:    "EXAM_NOT_DRAFT",
			Message: fmt.Sprintf("当前考试状态为 %s，仅草稿状态可发布", e.EffectiveState(dbNow)),
		})
	}
	if err := ValidateExamSchedule(e.StartAt, e.EndAt); err != nil {
		issues = append(issues, ExamPublishCheckIssue{
			Level:   "error",
			Code:    "INVALID_SCHEDULE",
			Message: "考试结束时间必须晚于开始时间且时长不超过 8 小时",
		})
	} else if !e.StartAt.After(dbNow) {
		issues = append(issues, ExamPublishCheckIssue{
			Level:   "error",
			Code:    "START_TIME_PASSED",
			Message: "发布考试时，开始时间必须晚于当前服务端时间",
		})
	}
	total, distinctProblems, readyCount, err := s.repo.CountDistinctProblemsInPaper(ctx, s.db, e.PaperID)
	if err != nil {
		return nil, err
	}
	if total == 0 {
		issues = append(issues, ExamPublishCheckIssue{
			Level:   "error",
			Code:    "EMPTY_PAPER",
			Message: "绑定试卷尚未配置任何题目",
		})
	} else {
		if total != distinctProblems {
			issues = append(issues, ExamPublishCheckIssue{
				Level:   "error",
				Code:    "DUPLICATE_PROBLEM",
				Message: "试卷中存在重复题目（同一题的不同版本不能重复入卷）",
			})
		}
		if total != readyCount {
			issues = append(issues, ExamPublishCheckIssue{
				Level:   "error",
				Code:    "VERSION_NOT_READY",
				Message: "试卷中存在尚未通过校验的题目版本（必须全部为 READY）",
			})
		}
	}
	memberCount, err := s.repo.CountExamMembers(ctx, s.db, examID)
	if err != nil {
		return nil, err
	}
	if memberCount == 0 {
		issues = append(issues, ExamPublishCheckIssue{
			Level:   "error",
			Code:    "NO_MEMBERS",
			Message: "考试名单为空，请先导入至少一名考生",
		})
	}
	ok := true
	for _, iss := range issues {
		if iss.Level == "error" {
			ok = false
			break
		}
	}
	return &ExamPublishCheckDTO{OK: ok, Problems: issues}, nil
}

// SetExamMembers 替换草稿考试的考生名单（对应 §5.3.9、§6.1 PUT /teacher/exams/{id}/members）。
func (s *ExamService) SetExamMembers(ctx context.Context, teacher *identity.AuthPrincipal, examID uint64, userIDs []uint64) error {
	if len(userIDs) == 0 {
		return fmt.Errorf("%w: exam members cannot be empty", protocol.ErrValidation)
	}
	return mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		e, err := s.repo.LockExamByID(ctx, tx, examID)
		if err != nil || !canManageExamOwner(teacher, e.OwnerID) {
			return protocol.ErrNotFound
		}
		if e.State != protocol.ExamDraft {
			return fmt.Errorf("%w: exam members are frozen after publish", protocol.ErrConflict)
		}
		return s.repo.ReplaceExamMembers(ctx, tx, examID, userIDs)
	})
}

// PublishExam 严格按锁顺序校验并封存试卷、固定环境、将考试置为 SCHEDULED 并写审计日志（对应 S03、UC-06）。
func (s *ExamService) PublishExam(ctx context.Context, teacher *identity.AuthPrincipal, examID uint64) error {
	return mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		dbNow, err := mysql.NowUTC(ctx, tx)
		if err != nil {
			return err
		}
		e, err := s.repo.LockExamByID(ctx, tx, examID)
		if err != nil || !canManageExamOwner(teacher, e.OwnerID) {
			return protocol.ErrNotFound
		}
		if e.State != protocol.ExamDraft {
			return fmt.Errorf("%w: exam is not in DRAFT state", protocol.ErrConflict)
		}
		if err := ValidateExamSchedule(e.StartAt, e.EndAt); err != nil {
			return err
		}
		if !e.StartAt.After(dbNow) {
			return fmt.Errorf("%w: start_at must be in the future when publishing", protocol.ErrConflict)
		}
		p, err := s.repo.LockPaperByID(ctx, tx, e.PaperID)
		if err != nil || !canManageExamOwner(teacher, p.OwnerID) {
			return protocol.ErrNotFound
		}
		total, distinctProblems, readyCount, err := s.repo.CountDistinctProblemsInPaper(ctx, tx, p.ID)
		if err != nil {
			return err
		}
		if total == 0 || total != distinctProblems || total != readyCount {
			return fmt.Errorf("%w: paper must contain non-empty distinct READY problems", protocol.ErrValidation)
		}
		memberCount, err := s.repo.CountExamMembers(ctx, tx, examID)
		if err != nil {
			return err
		}
		if memberCount == 0 {
			return fmt.Errorf("%w: exam must have at least one member", protocol.ErrValidation)
		}
		if p.Status == protocol.PaperDraft {
			if err := s.repo.SealPaper(ctx, tx, p.ID, dbNow); err != nil {
				return err
			}
		}
		if err := s.repo.MarkExamScheduled(ctx, tx, examID); err != nil {
			return err
		}
		return s.audit.Record(ctx, tx, logging.AuditEntry{
			ActorUserID: &teacher.UserID,
			Action:      "EXAM_PUBLISHED",
			TargetType:  "exam",
			TargetID:    examID,
			Detail:      map[string]any{"paperId": p.ID, "memberCount": memberCount},
			RequestID:   logging.RequestIDFromContext(ctx),
		})
	})
}

// CancelExam 仅允许所属教师在考试开始前取消考试（对应 T01、§6.1 POST /teacher/exams/{id}/cancel）。
func (s *ExamService) CancelExam(ctx context.Context, teacher *identity.AuthPrincipal, examID uint64, reason string) error {
	if strings.TrimSpace(reason) == "" {
		return fmt.Errorf("%w: cancel reason is required", protocol.ErrValidation)
	}
	return mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		dbNow, err := mysql.NowUTC(ctx, tx)
		if err != nil {
			return err
		}
		e, err := s.repo.LockExamByID(ctx, tx, examID)
		if err != nil || !canManageExamOwner(teacher, e.OwnerID) {
			return protocol.ErrNotFound
		}
		if !e.CanCancel(dbNow) {
			return fmt.Errorf("%w: cannot cancel started or finished exam", protocol.ErrConflict)
		}
		if err := s.repo.CancelExam(ctx, tx, examID); err != nil {
			return err
		}
		return s.audit.Record(ctx, tx, logging.AuditEntry{
			ActorUserID: &teacher.UserID,
			Action:      "EXAM_CANCELED",
			TargetType:  "exam",
			TargetID:    examID,
			Detail:      map[string]any{"reason": reason},
			RequestID:   logging.RequestIDFromContext(ctx),
		})
	})
}

// ListExams 返回本人名单内或本人拥有的考试概要（保留兼容接口）。
func (s *ExamService) ListExams(ctx context.Context, principal *identity.AuthPrincipal) ([]Exam, time.Time, error) {
	dbNow, err := mysql.NowUTC(ctx, s.db)
	if err != nil {
		return nil, time.Time{}, err
	}
	exams, err := s.repo.ListExamsForUser(ctx, principal.UserID, principal.Role)
	return exams, dbNow, err
}

// ListExamSummaries 分页返回对齐前端 ExamSummary 的考试列表。
func (s *ExamService) ListExamSummaries(ctx context.Context, principal *identity.AuthPrincipal, teacherOnly bool, page, size int) ([]ExamSummaryDTO, int64, error) {
	page, size = normalizeExamPage(page, size)
	dbNow, err := mysql.NowUTC(ctx, s.db)
	if err != nil {
		return nil, 0, err
	}
	return s.repo.ListExamSummariesForUser(ctx, principal.UserID, principal.Role, teacherOnly, dbNow, page, size)
}

// GetExamDetail 返回对齐前端 ExamDetail 的考试详情；未开始时考生 problems 恒为空数组（对应 UC-07、FT-03）。
func (s *ExamService) GetExamDetail(ctx context.Context, principal *identity.AuthPrincipal, examID uint64) (*ExamDetailDTO, error) {
	dbNow, err := mysql.NowUTC(ctx, s.db)
	if err != nil {
		return nil, err
	}
	e, err := s.repo.FindExamByID(ctx, examID)
	if err != nil {
		return nil, protocol.ErrNotFound
	}
	isOwnerOrAdmin := canManageExamOwner(principal, e.OwnerID)
	isMember, err := s.repo.IsExamMember(ctx, s.db, examID, principal.UserID)
	if err != nil {
		return nil, err
	}
	if !isOwnerOrAdmin && !isMember {
		return nil, protocol.ErrNotFound
	}
	paperTitle, ownerName, memberCount, err := s.repo.FindExamMeta(ctx, examID)
	if err != nil {
		return nil, err
	}
	eff := e.EffectiveState(dbNow)

	paperItems, err := s.repo.ListPaperItems(ctx, s.db, e.PaperID)
	if err != nil {
		return nil, err
	}
	var maxScoreCents int64
	for _, it := range paperItems {
		maxScoreCents += parseScoreCents(it.FullScore)
	}

	problems := make([]ExamProblemSummaryDTO, 0)
	if isOwnerOrAdmin || eff == protocol.ExamRunning || eff == protocol.ExamGrading || eff == protocol.ExamClosed {
		problems, err = s.repo.ListExamProblemsForViewer(ctx, examID, principal.UserID)
		if err != nil {
			return nil, err
		}
	}

	var entered bool
	var myScore *float64
	if rec, err := s.repo.FindExamRecord(ctx, s.db, examID, principal.UserID); err == nil {
		entered = rec.JoinedAt != nil
		if eff == protocol.ExamClosed && rec.TotalScore != nil {
			v := centsToDisplayNumber(parseScoreCents(*rec.TotalScore))
			myScore = &v
		}
	}
	var mc *int
	if isOwnerOrAdmin {
		v := memberCount
		mc = &v
	}
	var pubAt *time.Time
	if e.GradesPublishedAt != nil {
		t := e.GradesPublishedAt.UTC()
		pubAt = &t
	}
	return &ExamDetailDTO{
		ExamSummaryDTO: ExamSummaryDTO{
			ID:          strconv.FormatUint(e.ID, 10),
			Title:       e.Title,
			State:       eff,
			StartAt:     e.StartAt.UTC(),
			EndAt:       e.EndAt.UTC(),
			PaperTitle:  paperTitle,
			OwnerName:   ownerName,
			MemberCount: mc,
			IsMember:    isMember,
		},
		ServerTime:        dbNow.UTC(),
		FeedbackPolicy:    e.FeedbackPolicy,
		AllowedLanguages:  e.ParseAllowedLanguages(),
		EnvironmentDigest: e.EnvironmentDigest,
		MaxScore:          centsToDisplayNumber(maxScoreCents),
		Problems:          problems,
		MyScore:           myScore,
		GradesPublishedAt: pubAt,
		Entered:           entered,
	}, nil
}

// EnterExam 校验名单、服务端时间与状态后，幂等创建或复用唯一 exam_record 并返回试卷项（对应 UC-07、S05）。
func (s *ExamService) EnterExam(ctx context.Context, principal *identity.AuthPrincipal, examID uint64) (*ExamRecord, []PaperItem, protocol.ExamState, time.Time, error) {
	var rec *ExamRecord
	var items []PaperItem
	var eff protocol.ExamState
	var dbNow time.Time
	err := mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		var err error
		dbNow, err = mysql.NowUTC(ctx, tx)
		if err != nil {
			return err
		}
		e, err := s.repo.FindExamByID(ctx, examID)
		if err != nil {
			return protocol.ErrNotFound
		}
		isMember, err := s.repo.IsExamMember(ctx, tx, examID, principal.UserID)
		if err != nil || !isMember {
			return protocol.ErrForbidden
		}
		eff = e.EffectiveState(dbNow)
		if eff == protocol.ExamDraft || eff == protocol.ExamScheduled || eff == protocol.ExamCanceled {
			return fmt.Errorf("%w: exam has not started", protocol.ErrExamNotActive)
		}
		rec, err = s.repo.UpsertExamRecordOnEnter(ctx, tx, examID, principal.UserID, dbNow)
		if err != nil {
			return err
		}
		items, err = s.repo.ListPaperItems(ctx, tx, e.PaperID)
		return err
	})
	return rec, items, eff, dbNow, err
}

// GetExamProblemView 解析试卷中的固定题目版本与公开样例；未开考前对考生不可读（对应 §6.1 GET /exams/{id}/problems/{problemId}）。
func (s *ExamService) GetExamProblemView(ctx context.Context, principal *identity.AuthPrincipal, examID, problemID uint64) (*ExamProblemViewDTO, error) {
	dbNow, err := mysql.NowUTC(ctx, s.db)
	if err != nil {
		return nil, err
	}
	e, err := s.repo.FindExamByID(ctx, examID)
	if err != nil {
		return nil, protocol.ErrNotFound
	}
	isOwnerOrAdmin := canManageExamOwner(principal, e.OwnerID)
	if !isOwnerOrAdmin {
		isMember, err := s.repo.IsExamMember(ctx, s.db, examID, principal.UserID)
		if err != nil || !isMember {
			return nil, protocol.ErrNotFound
		}
		eff := e.EffectiveState(dbNow)
		if eff == protocol.ExamDraft || eff == protocol.ExamScheduled || eff == protocol.ExamCanceled {
			return nil, fmt.Errorf("%w: exam problem not available before start", protocol.ErrExamNotActive)
		}
	}
	raw, err := s.repo.FindExamProblemDetail(ctx, examID, problemID)
	if err != nil {
		return nil, err
	}
	var allowed []protocol.Language
	if err := json.Unmarshal([]byte(raw.AllowedLanguages), &allowed); err != nil || len(allowed) == 0 {
		allowed = []protocol.Language{protocol.LangCPP17}
	}
	samples := make([]ExamSampleTextDTO, 0, len(raw.Samples))
	for _, sc := range raw.Samples {
		samples = append(samples, ExamSampleTextDTO{
			Ordinal:        sc.Ordinal,
			Input:          s.readSampleText(ctx, sc.InputKey),
			ExpectedOutput: s.readSampleText(ctx, sc.ExpectedKey),
		})
	}
	fs := centsToDisplayNumber(parseScoreCents(raw.FullScore))
	return &ExamProblemViewDTO{
		ID:                strconv.FormatUint(raw.ProblemID, 10),
		Title:             raw.Title,
		VersionID:         strconv.FormatUint(raw.ProblemVersionID, 10),
		VersionNo:         raw.VersionNo,
		StatementMarkdown: raw.StatementMD,
		Difficulty:        raw.Difficulty,
		CheckerType:       raw.CheckerType,
		Limits: protocol.ExecutionLimits{
			TimeLimitMS:      raw.TimeLimitMS,
			WallLimitMS:      raw.WallLimitMS,
			MemoryLimitKB:    raw.MemoryLimitKB,
			OutputLimitBytes: raw.OutputLimitBytes,
		},
		Samples:         samples,
		Language:        allowed[0],
		Languages:       allowed,
		FeedbackPolicy:  string(protocol.FeedbackVerdictOnly),
		HasVisibleCases: len(samples) > 0,
		OwnerName:       raw.OwnerName,
		Organization:    "软件工程课程组",
		FullScore:       &fs,
	}, nil
}

func (s *ExamService) readSampleText(ctx context.Context, key string) string {
	if s.artifacts == nil || key == "" {
		return ""
	}
	rc, err := s.artifacts.Open(ctx, key)
	if err != nil {
		return ""
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, 64*1024))
	if err != nil {
		return ""
	}
	return string(b)
}

// GradingService 协调考试阅卷汇总与成绩发布（对应 UC-08、UC-09、R05、S05、BR-09..BR-15）。
type GradingService struct {
	db      *sqlx.DB
	exams   ExamRepository
	subRead SubmissionQueryRepository
	audit   logging.AuditRepository
}

// NewGradingService 构造阅卷与成绩发布服务。
func NewGradingService(db *sqlx.DB, exams ExamRepository, subRead SubmissionQueryRepository, audit logging.AuditRepository) *GradingService {
	return &GradingService{
		db:      db,
		exams:   exams,
		subRead: subRead,
		audit:   audit,
	}
}

// PreviewGrades 返回对齐前端 ExamGradeSummary 的阅卷汇总与阻塞项清单（对应 UC-08、BR-13）。
func (s *GradingService) PreviewGrades(ctx context.Context, teacher *identity.AuthPrincipal, examID uint64) (*ExamGradeSummaryDTO, error) {
	dbNow, err := mysql.NowUTC(ctx, s.db)
	if err != nil {
		return nil, err
	}
	e, err := s.exams.FindExamByID(ctx, examID)
	if err != nil || !canManageExamOwner(teacher, e.OwnerID) {
		return nil, protocol.ErrNotFound
	}
	pendingIDs, err := s.subRead.ListPendingSubmissionIDsByExam(ctx, s.db, examID)
	if err != nil {
		return nil, err
	}
	sysErrIDs, err := s.subRead.ListSystemErrorIDsByExam(ctx, s.db, examID)
	if err != nil {
		return nil, err
	}
	members, err := s.exams.ListExamMembers(ctx, s.db, examID)
	if err != nil {
		return nil, err
	}
	records, err := s.exams.ListExamRecords(ctx, s.db, examID)
	if err != nil {
		return nil, err
	}
	items, err := s.exams.ListPaperItems(ctx, s.db, e.PaperID)
	if err != nil {
		return nil, err
	}
	accepted, err := s.subRead.ListAcceptedRecordItems(ctx, s.db, examID)
	if err != nil {
		return nil, err
	}
	stats, err := s.subRead.ListMemberSubmissionStats(ctx, s.db, examID)
	if err != nil {
		return nil, err
	}

	var maxScoreCents int64
	for _, it := range items {
		maxScoreCents += parseScoreCents(it.FullScore)
	}
	totals := computeTotalByRecord(records, items, accepted)
	recByUser := make(map[uint64]ExamRecord, len(records))
	for _, rec := range records {
		recByUser[rec.UserID] = rec
	}
	statByUser := make(map[uint64]MemberSubmissionStat, len(stats))
	for _, st := range stats {
		statByUser[st.UserID] = st
	}

	eff := e.EffectiveState(dbNow)
	published := eff == protocol.ExamClosed
	rows := make([]StudentGradeRowDTO, 0, len(members))
	for _, m := range members {
		uid, _ := strconv.ParseUint(m.UserID, 10, 64)
		st := statByUser[uid]
		var totalPtr *float64
		if rec, ok := recByUser[uid]; ok {
			if published && rec.TotalScore != nil {
				v := centsToDisplayNumber(parseScoreCents(*rec.TotalScore))
				totalPtr = &v
			} else {
				v := centsToDisplayNumber(parseScoreCents(totals[rec.ID]))
				totalPtr = &v
			}
		} else {
			zero := 0.0
			totalPtr = &zero
		}
		rows = append(rows, StudentGradeRowDTO{
			UserID:           m.UserID,
			DisplayName:      m.DisplayName,
			Username:         m.Username,
			TotalScore:       totalPtr,
			SubmittedCount:   st.SubmittedCount,
			PendingCount:     st.PendingCount,
			SystemErrorCount: st.SystemErrorCount,
			JoinedAt:         m.JoinedAt,
		})
	}

	blockers := make([]GradeBlockerDTO, 0, len(pendingIDs)+len(sysErrIDs))
	for _, id := range pendingIDs {
		blockers = append(blockers, GradeBlockerDTO{
			SubmissionID: strconv.FormatUint(id, 10),
			Reason:       "提交仍在评测或等待重试中（非终态）",
		})
	}
	for _, id := range sysErrIDs {
		blockers = append(blockers, GradeBlockerDTO{
			SubmissionID: strconv.FormatUint(id, 10),
			Reason:       "存在未处理的系统故障（SYSTEM_ERROR），需由管理员人工恢复后才可发布成绩",
		})
	}

	var pubAt *time.Time
	if e.GradesPublishedAt != nil {
		t := e.GradesPublishedAt.UTC()
		pubAt = &t
	}
	return &ExamGradeSummaryDTO{
		ExamID:       strconv.FormatUint(examID, 10),
		State:        eff,
		Published:    published,
		PublishedAt:  pubAt,
		MaxScore:     centsToDisplayNumber(maxScoreCents),
		Blockers:     blockers,
		PendingTasks: int64(len(pendingIDs)),
		SystemErrors: int64(len(sysErrIDs)),
		Rows:         rows,
	}, nil
}

// PublishGrades 锁定考试行，确认已截止、无待评测且无未解决 SYSTEM_ERROR，补建未进入者 0 分记录并发布总分（对应 S05、BR-13、BR-14）。
func (s *GradingService) PublishGrades(ctx context.Context, teacher *identity.AuthPrincipal, examID uint64) error {
	return mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		dbNow, err := mysql.NowUTC(ctx, tx)
		if err != nil {
			return err
		}
		e, err := s.exams.LockExamByID(ctx, tx, examID)
		if err != nil || !canManageExamOwner(teacher, e.OwnerID) {
			return protocol.ErrNotFound
		}
		eff := e.EffectiveState(dbNow)
		if eff == protocol.ExamClosed {
			return fmt.Errorf("%w: grades already published", protocol.ErrConflict)
		}
		if eff != protocol.ExamGrading {
			return fmt.Errorf("%w: exam has not ended", protocol.ErrConflict)
		}
		pending, err := s.subRead.CountPendingByExam(ctx, tx, examID)
		if err != nil {
			return err
		}
		if pending > 0 {
			return fmt.Errorf("%w: %d submissions still pending", protocol.ErrSystemErrorBlocksPublish, pending)
		}
		sysErrIDs, err := s.subRead.ListSystemErrorIDsByExam(ctx, tx, examID)
		if err != nil {
			return err
		}
		if len(sysErrIDs) > 0 {
			return fmt.Errorf("%w: unresolved SYSTEM_ERROR submissions exist", protocol.ErrSystemErrorBlocksPublish)
		}

		// BR-14: 为未进入考试的名单成员补建 exam_record（joined_at 保持 NULL）
		if err := s.exams.InsertMissingExamRecords(ctx, tx, examID); err != nil {
			return err
		}
		records, err := s.exams.ListExamRecords(ctx, tx, examID)
		if err != nil {
			return err
		}
		items, err := s.exams.ListPaperItems(ctx, tx, e.PaperID)
		if err != nil {
			return err
		}
		accepted, err := s.subRead.ListAcceptedRecordItems(ctx, tx, examID)
		if err != nil {
			return err
		}

		totals := computeTotalByRecord(records, items, accepted)
		for recID, total := range totals {
			if err := s.exams.UpdateRecordTotalScore(ctx, tx, recID, total); err != nil {
				return err
			}
		}
		if err := s.exams.CloseExamWithGrades(ctx, tx, examID, dbNow); err != nil {
			return err
		}
		return s.audit.Record(ctx, tx, logging.AuditEntry{
			ActorUserID: &teacher.UserID,
			Action:      "EXAM_GRADES_PUBLISHED",
			TargetType:  "exam",
			TargetID:    examID,
			Detail:      map[string]any{"recordCount": len(records)},
			RequestID:   logging.RequestIDFromContext(ctx),
		})
	})
}

// GetMyGrade 仅在考试 CLOSED 后返回本人分题明细与总分，未发布返回 published=false（对应 UC-09、§6.1 GET /exams/{id}/my-grade）。
func (s *GradingService) GetMyGrade(ctx context.Context, student *identity.AuthPrincipal, examID uint64) (*MyGradeDTO, error) {
	e, err := s.exams.FindExamByID(ctx, examID)
	if err != nil {
		return nil, protocol.ErrNotFound
	}
	ok, err := s.exams.IsExamMember(ctx, s.db, examID, student.UserID)
	if err != nil || !ok {
		return nil, protocol.ErrNotFound
	}
	itemDetails, err := s.exams.ListPaperItemDetails(ctx, s.db, e.PaperID)
	if err != nil {
		return nil, err
	}
	paperItems, err := s.exams.ListPaperItems(ctx, s.db, e.PaperID)
	if err != nil {
		return nil, err
	}
	var maxScoreCents int64
	itemIDByOrdinal := make(map[uint16]uint64, len(paperItems))
	for _, it := range paperItems {
		maxScoreCents += parseScoreCents(it.FullScore)
		itemIDByOrdinal[it.Ordinal] = it.ID
	}

	if e.State != protocol.ExamClosed {
		return &MyGradeDTO{
			ExamID:      strconv.FormatUint(examID, 10),
			ExamTitle:   e.Title,
			TotalScore:  nil,
			MaxScore:    centsToDisplayNumber(maxScoreCents),
			PublishedAt: nil,
			Published:   false,
			Items:       []GradeItemDTO{},
		}, nil
	}

	rec, err := s.exams.FindExamRecord(ctx, s.db, examID, student.UserID)
	if err != nil {
		return nil, err
	}
	accepted, err := s.subRead.ListAcceptedRecordItems(ctx, s.db, examID)
	if err != nil {
		return nil, err
	}
	acSet := make(map[uint64]bool)
	for _, a := range accepted {
		if a.ExamRecordID == rec.ID {
			acSet[a.PaperItemID] = true
		}
	}
	verdicts, _ := s.subRead.ListStudentItemVerdicts(ctx, s.db, examID, student.UserID)
	bestByItem := make(map[uint64]StudentItemVerdict)
	for _, v := range verdicts {
		if _, exists := bestByItem[v.PaperItemID]; !exists {
			bestByItem[v.PaperItemID] = v
		}
	}

	gradeItems := make([]GradeItemDTO, 0, len(itemDetails))
	for _, d := range itemDetails {
		piID := itemIDByOrdinal[d.Ordinal]
		earned := 0.0
		if acSet[piID] {
			earned = d.FullScore
		}
		var verd *protocol.Verdict
		var subID *string
		if bv, ok := bestByItem[piID]; ok {
			verd = bv.Verdict
			sID := strconv.FormatUint(bv.SubmissionID, 10)
			subID = &sID
		}
		gradeItems = append(gradeItems, GradeItemDTO{
			ProblemID:    d.ProblemID,
			Title:        d.Title,
			Ordinal:      d.Ordinal,
			FullScore:    d.FullScore,
			Score:        earned,
			Verdict:      verd,
			SubmissionID: subID,
		})
	}
	var totalPtr *float64
	if rec.TotalScore != nil {
		v := centsToDisplayNumber(parseScoreCents(*rec.TotalScore))
		totalPtr = &v
	} else {
		zero := 0.0
		totalPtr = &zero
	}
	var pubAt *time.Time
	if e.GradesPublishedAt != nil {
		t := e.GradesPublishedAt.UTC()
		pubAt = &t
	}
	return &MyGradeDTO{
		ExamID:      strconv.FormatUint(examID, 10),
		ExamTitle:   e.Title,
		TotalScore:  totalPtr,
		MaxScore:    centsToDisplayNumber(maxScoreCents),
		PublishedAt: pubAt,
		Published:   true,
		Items:       gradeItems,
	}, nil
}

// parseScoreCents 将 DECIMAL(8,2) 字符串转为整数分，避免 float64（对应 §4.2）。
func parseScoreCents(s string) int64 {
	parts := strings.SplitN(strings.TrimSpace(s), ".", 2)
	whole, _ := strconv.ParseInt(parts[0], 10, 64)
	var frac int64
	if len(parts) == 2 {
		f := parts[1]
		if len(f) == 1 {
			f += "0"
		} else if len(f) > 2 {
			f = f[:2]
		}
		frac, _ = strconv.ParseInt(f, 10, 64)
	}
	return whole*100 + frac
}

func formatCents(cents int64) string {
	return fmt.Sprintf("%d.%02d", cents/100, cents%100)
}

func computeTotalByRecord(records []ExamRecord, items []PaperItem, accepted []AcceptedRecordItem) map[uint64]string {
	acMap := make(map[uint64]map[uint64]bool)
	for _, a := range accepted {
		if acMap[a.ExamRecordID] == nil {
			acMap[a.ExamRecordID] = make(map[uint64]bool)
		}
		acMap[a.ExamRecordID][a.PaperItemID] = true
	}
	out := make(map[uint64]string, len(records))
	for _, rec := range records {
		var sumCents int64
		for _, it := range items {
			if acMap[rec.ID][it.ID] {
				sumCents += parseScoreCents(it.FullScore)
			}
		}
		out[rec.ID] = formatCents(sumCents)
	}
	return out
}

func computeGradeRows(records []ExamRecord, items []PaperItem, accepted []AcceptedRecordItem) []GradeSummaryRow {
	totals := computeTotalByRecord(records, items, accepted)
	rows := make([]GradeSummaryRow, 0, len(records))
	for _, rec := range records {
		var joined *string
		if rec.JoinedAt != nil {
			s := rec.JoinedAt.UTC().Format(time.RFC3339)
			joined = &s
		}
		rows = append(rows, GradeSummaryRow{
			UserID:     rec.UserID,
			JoinedAt:   joined,
			TotalScore: totals[rec.ID],
		})
	}
	return rows
}
