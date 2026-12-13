package exam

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

	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/logging"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/mysql"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// CreateExam 创建草稿考试并绑定自己的试卷与受信任编译环境摘要（对应 UC-06、§6.1 POST /teacher/exams）。
func (s *ExamService) CreateExam(ctx context.Context, teacher *protocol.Principal, paperID uint64, title string, startAt, endAt time.Time) (*Exam, error) {
	trimmedTitle := strings.TrimSpace(title)
	if trimmedTitle == "" || len(trimmedTitle) > 200 {
		return nil, fmt.Errorf("%w: invalid exam title", protocol.ErrValidation)
	}
	if err := ValidateExamSchedule(startAt, endAt); err != nil {
		return nil, err
	}
	e := &Exam{
		OwnerID:           teacher.UserID,
		PaperID:           paperID,
		Title:             trimmedTitle,
		State:             protocol.ExamDraft,
		StartAt:           startAt.UTC(),
		EndAt:             endAt.UTC(),
		EnvironmentDigest: s.trustedEnvDigest,
		AllowedLanguages:  s.defaultAllowedLang,
		FeedbackPolicy:    protocol.FeedbackVerdictOnly,
	}
	err := mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		p, err := s.repo.LockPaperByID(ctx, tx, paperID)
		if err != nil {
			if errors.Is(err, protocol.ErrNotFound) {
				return protocol.ErrNotFound
			}
			return fmt.Errorf("lock paper: %w", err)
		}
		if !canManageExamOwner(teacher, p.OwnerID) {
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
func (s *ExamService) GetExamDraft(ctx context.Context, actor *protocol.Principal, examID uint64) (*ExamDraftDTO, error) {
	dbNow, err := mysql.NowUTC(ctx, s.db)
	if err != nil {
		return nil, err
	}
	e, err := s.repo.FindExamByID(ctx, examID)
	if err != nil {
		if errors.Is(err, protocol.ErrNotFound) {
			return nil, protocol.ErrNotFound
		}
		return nil, fmt.Errorf("find exam: %w", err)
	}
	if !canManageExamOwner(actor, e.OwnerID) {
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
func (s *ExamService) CheckExamPublish(ctx context.Context, actor *protocol.Principal, examID uint64) (*ExamPublishCheckDTO, error) {
	dbNow, err := mysql.NowUTC(ctx, s.db)
	if err != nil {
		return nil, err
	}
	e, err := s.repo.FindExamByID(ctx, examID)
	if err != nil {
		if errors.Is(err, protocol.ErrNotFound) {
			return nil, protocol.ErrNotFound
		}
		return nil, fmt.Errorf("find exam: %w", err)
	}
	if !canManageExamOwner(actor, e.OwnerID) {
		return nil, protocol.ErrNotFound
	}
	issues := collectExamStateAndScheduleIssues(e, dbNow)
	paperIssues, err := s.collectPaperPublishIssues(ctx, actor, e.PaperID)
	if err != nil {
		return nil, err
	}
	issues = append(issues, paperIssues...)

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

func collectExamStateAndScheduleIssues(e *Exam, dbNow time.Time) []ExamPublishCheckIssue {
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
	return issues
}

func (s *ExamService) collectPaperPublishIssues(ctx context.Context, actor *protocol.Principal, paperID uint64) ([]ExamPublishCheckIssue, error) {
	audits, err := s.repo.ListPaperProblemAudits(ctx, s.db, paperID)
	if err != nil {
		return nil, err
	}
	if len(audits) == 0 {
		return []ExamPublishCheckIssue{{
			Level:   "error",
			Code:    "EMPTY_PAPER",
			Message: "绑定试卷尚未配置任何题目",
		}}, nil
	}
	var issues []ExamPublishCheckIssue
	seenProblems := make(map[uint64]struct{}, len(audits))
	var duplicateProblem, notReady, inaccessible, hasPublic bool
	var totalCents int64
	isAdmin := actor != nil && actor.Role == protocol.RoleAdmin
	for _, a := range audits {
		if _, dup := seenProblems[a.ProblemID]; dup {
			duplicateProblem = true
		}
		seenProblems[a.ProblemID] = struct{}{}
		if a.VersionStatus != protocol.VersionReady {
			notReady = true
		}
		if a.ProblemStatus != protocol.ProblemActive || (!isAdmin && a.Visibility != protocol.VisibilityPublic && (actor == nil || a.OwnerID != actor.UserID)) {
			inaccessible = true
		}
		if a.Visibility == protocol.VisibilityPublic {
			hasPublic = true
		}
		totalCents += parseScoreCents(a.FullScore)
	}
	if duplicateProblem {
		issues = append(issues, ExamPublishCheckIssue{
			Level:   "error",
			Code:    "DUPLICATE_PROBLEM",
			Message: "试卷中存在重复题目（同一题的不同版本不能重复入卷）",
		})
	}
	if notReady {
		issues = append(issues, ExamPublishCheckIssue{
			Level:   "error",
			Code:    "VERSION_NOT_READY",
			Message: "试卷中存在尚未通过校验的题目版本（必须全部为 READY）",
		})
	}
	if inaccessible {
		issues = append(issues, ExamPublishCheckIssue{
			Level:   "error",
			Code:    "INACCESSIBLE_PROBLEM",
			Message: "试卷中包含已归档或无权使用的他人私有题目",
		})
	}
	if totalCents > protocol.MaxPaperTotalScoreCents {
		issues = append(issues, ExamPublishCheckIssue{
			Level:   "error",
			Code:    "TOTAL_SCORE_EXCEEDED",
			Message: "试卷总分超过系统上限 10000.00，请调整各题分值",
		})
	}
	if hasPublic {
		issues = append(issues, ExamPublishCheckIssue{
			Level:   "warn",
			Code:    "PUBLIC_PROBLEM_IN_EXAM",
			Message: "试卷包含公开题库（PUBLIC）题目：考生可能通过练习模式获取样例差异，正式考试建议使用私有（PRIVATE）题目（ISSUE-007）",
		})
	}
	return issues, nil
}

// SetExamMembers 替换草稿考试的考生名单（对应 §5.3.9、§6.1 PUT /teacher/exams/{id}/members）。
func (s *ExamService) SetExamMembers(ctx context.Context, teacher *protocol.Principal, examID uint64, userIDs []uint64) error {
	if len(userIDs) == 0 {
		return fmt.Errorf("%w: exam members cannot be empty", protocol.ErrValidation)
	}
	return mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		e, err := s.repo.LockExamByID(ctx, tx, examID)
		if err != nil {
			if errors.Is(err, protocol.ErrNotFound) {
				return protocol.ErrNotFound
			}
			return fmt.Errorf("lock exam: %w", err)
		}
		if !canManageExamOwner(teacher, e.OwnerID) {
			return protocol.ErrNotFound
		}
		if e.State != protocol.ExamDraft {
			return fmt.Errorf("%w: exam members are frozen after publish", protocol.ErrConflict)
		}
		if err := s.repo.VerifyActiveUsersExist(ctx, tx, userIDs); err != nil {
			return err
		}
		return s.repo.ReplaceExamMembers(ctx, tx, examID, userIDs)
	})
}

// PublishExam 严格按锁顺序校验并封存试卷、固定环境、将考试置为 SCHEDULED 并写审计日志（对应 S03、UC-06）。
func (s *ExamService) PublishExam(ctx context.Context, teacher *protocol.Principal, examID uint64) error {
	return mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		dbNow, err := mysql.NowUTC(ctx, tx)
		if err != nil {
			return err
		}
		e, err := s.repo.LockExamByID(ctx, tx, examID)
		if err != nil {
			if errors.Is(err, protocol.ErrNotFound) {
				return protocol.ErrNotFound
			}
			return fmt.Errorf("lock exam: %w", err)
		}
		if !canManageExamOwner(teacher, e.OwnerID) {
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
		if err != nil {
			if errors.Is(err, protocol.ErrNotFound) {
				return protocol.ErrNotFound
			}
			return fmt.Errorf("lock paper: %w", err)
		}
		if !canManageExamOwner(teacher, p.OwnerID) {
			return protocol.ErrNotFound
		}
		audits, err := s.repo.ListPaperProblemAudits(ctx, tx, p.ID)
		if err != nil {
			return err
		}
		if len(audits) == 0 {
			return fmt.Errorf("%w: paper must contain non-empty distinct READY problems", protocol.ErrValidation)
		}
		seenProblems := make(map[uint64]struct{}, len(audits))
		var totalCents int64
		isAdmin := teacher.Role == protocol.RoleAdmin
		for _, a := range audits {
			if _, dup := seenProblems[a.ProblemID]; dup {
				return fmt.Errorf("%w: paper contains duplicate problem", protocol.ErrValidation)
			}
			seenProblems[a.ProblemID] = struct{}{}
			if a.VersionStatus != protocol.VersionReady {
				return fmt.Errorf("%w: paper must contain only READY problem versions", protocol.ErrValidation)
			}
			// ISSUE-004: 发布考试前二次复核全部题目对当前教师合法可见且未归档
			if a.ProblemStatus != protocol.ProblemActive || (!isAdmin && a.Visibility != protocol.VisibilityPublic && a.OwnerID != teacher.UserID) {
				return protocol.ErrNotFound
			}
			totalCents += parseScoreCents(a.FullScore)
		}
		// ISSUE-006: 校验试卷总分不超过 exam_record.total_score 上限 10000.00
		if totalCents > protocol.MaxPaperTotalScoreCents {
			return fmt.Errorf("%w: paper total score exceeds 10000.00", protocol.ErrValidation)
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
func (s *ExamService) CancelExam(ctx context.Context, teacher *protocol.Principal, examID uint64, reason string) error {
	if strings.TrimSpace(reason) == "" {
		return fmt.Errorf("%w: cancel reason is required", protocol.ErrValidation)
	}
	return mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		dbNow, err := mysql.NowUTC(ctx, tx)
		if err != nil {
			return err
		}
		e, err := s.repo.LockExamByID(ctx, tx, examID)
		if err != nil {
			if errors.Is(err, protocol.ErrNotFound) {
				return protocol.ErrNotFound
			}
			return fmt.Errorf("lock exam: %w", err)
		}
		if !canManageExamOwner(teacher, e.OwnerID) {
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

// ListExamSummaries 分页返回对齐前端 ExamSummary 的考试列表。
func (s *ExamService) ListExamSummaries(ctx context.Context, principal *protocol.Principal, teacherOnly bool, page, size int) ([]ExamSummaryDTO, int64, error) {
	dbNow, err := mysql.NowUTC(ctx, s.db)
	if err != nil {
		return nil, 0, err
	}
	return s.repo.ListExamSummariesForUser(ctx, principal.UserID, principal.Role, teacherOnly, dbNow, page, size)
}

// GetExamDetail 返回对齐前端 ExamDetail 的考试详情；未开始时考生 problems 恒为空数组（对应 UC-07、FT-03）。
func (s *ExamService) GetExamDetail(ctx context.Context, principal *protocol.Principal, examID uint64) (*ExamDetailDTO, error) {
	dbNow, err := mysql.NowUTC(ctx, s.db)
	if err != nil {
		return nil, err
	}
	e, err := s.repo.FindExamByID(ctx, examID)
	if err != nil {
		if errors.Is(err, protocol.ErrNotFound) {
			return nil, protocol.ErrNotFound
		}
		return nil, fmt.Errorf("find exam: %w", err)
	}
	isOwnerOrAdmin := canManageExamOwner(principal, e.OwnerID)
	isMember, err := s.repo.IsExamMember(ctx, s.db, examID, principal.UserID)
	if err != nil {
		return nil, err
	}
	if !isOwnerOrAdmin && (!isMember || e.State == protocol.ExamDraft) {
		return nil, protocol.ErrNotFound
	}
	paperTitle, ownerName, memberCount, err := s.repo.FindExamMeta(ctx, examID)
	if err != nil {
		return nil, err
	}
	paperItems, err := s.repo.ListPaperItems(ctx, s.db, e.PaperID)
	if err != nil {
		return nil, err
	}
	eff := e.EffectiveState(dbNow)
	problems, err := s.loadVisibleExamProblems(ctx, examID, principal.UserID, isOwnerOrAdmin, eff)
	if err != nil {
		return nil, err
	}
	entered, myScore := s.loadViewerExamStatus(ctx, examID, principal.UserID, eff)
	var mc *int
	if isOwnerOrAdmin {
		v := memberCount
		mc = &v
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
		MaxScore:          centsToDisplayNumber(sumPaperMaxScoreCents(paperItems)),
		Problems:          problems,
		MyScore:           myScore,
		GradesPublishedAt: utcTimePtr(e.GradesPublishedAt),
		Entered:           entered,
	}, nil
}

func (s *ExamService) loadVisibleExamProblems(ctx context.Context, examID, userID uint64, isOwnerOrAdmin bool, eff protocol.ExamState) ([]ExamProblemSummaryDTO, error) {
	if isOwnerOrAdmin || eff == protocol.ExamRunning || eff == protocol.ExamGrading || eff == protocol.ExamClosed {
		return s.repo.ListExamProblemsForViewer(ctx, examID, userID)
	}
	return make([]ExamProblemSummaryDTO, 0), nil
}

func (s *ExamService) loadViewerExamStatus(ctx context.Context, examID, userID uint64, eff protocol.ExamState) (bool, *float64) {
	rec, err := s.repo.FindExamRecord(ctx, s.db, examID, userID)
	if err != nil {
		return false, nil
	}
	entered := rec.JoinedAt != nil
	if eff == protocol.ExamClosed && rec.TotalScore != nil {
		v := centsToDisplayNumber(parseScoreCents(*rec.TotalScore))
		return entered, &v
	}
	return entered, nil
}

// EnterExam 校验名单、服务端时间与状态后，仅在 RUNNING 状态幂等创建或复用唯一 exam_record 并返回试卷项（对应 UC-07、S05、ISSUE-007）。
func (s *ExamService) EnterExam(ctx context.Context, principal *protocol.Principal, examID uint64) (*ExamRecord, []PaperItem, protocol.ExamState, time.Time, error) {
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
		e, err := s.repo.LockExamByID(ctx, tx, examID)
		if err != nil {
			if errors.Is(err, protocol.ErrNotFound) {
				return protocol.ErrNotFound
			}
			return fmt.Errorf("lock exam: %w", err)
		}
		isMember, err := s.repo.IsExamMember(ctx, tx, examID, principal.UserID)
		if err != nil {
			return fmt.Errorf("check exam member: %w", err)
		}
		if !isMember {
			return protocol.ErrForbidden
		}
		eff = e.EffectiveState(dbNow)
		// ISSUE-007: 白名单仅放行 RUNNING 状态，禁止未开考或闭卷后（GRADING/CLOSED）伪造 joined_at
		if eff != protocol.ExamRunning {
			return fmt.Errorf("%w: exam is not in RUNNING state (%s)", protocol.ErrExamNotActive, eff)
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
func (s *ExamService) GetExamProblemView(ctx context.Context, principal *protocol.Principal, examID, problemID uint64) (*ExamProblemViewDTO, error) {
	dbNow, err := mysql.NowUTC(ctx, s.db)
	if err != nil {
		return nil, err
	}
	e, err := s.repo.FindExamByID(ctx, examID)
	if err != nil {
		if errors.Is(err, protocol.ErrNotFound) {
			return nil, protocol.ErrNotFound
		}
		return nil, fmt.Errorf("find exam: %w", err)
	}
	if !canManageExamOwner(principal, e.OwnerID) {
		isMember, err := s.repo.IsExamMember(ctx, s.db, examID, principal.UserID)
		if err != nil {
			return nil, fmt.Errorf("check exam member: %w", err)
		}
		if !isMember {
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
	allowed := protocol.ParseAllowedLanguages(raw.AllowedLanguages)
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
		Organization:    protocol.DefaultOrganization,
		FullScore:       &fs,
	}, nil
}

func (s *ExamService) readSampleText(ctx context.Context, key string) string {
	if s.artifacts == nil || key == "" {
		return ""
	}
	rc, err := s.artifacts.Open(ctx, key)
	if err != nil {
		slog.Warn("open exam sample artifact failed", "objectKey", key, "requestId", logging.RequestIDFromContext(ctx), "error", err)
		return ""
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, 64*1024+4))
	if err != nil {
		slog.Warn("read exam sample artifact failed", "objectKey", key, "requestId", logging.RequestIDFromContext(ctx), "error", err)
		return ""
	}
	return protocol.TruncateUTF8Bytes(string(b), 64*1024)
}
