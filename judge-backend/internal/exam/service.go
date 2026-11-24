package exam

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/SoftalkEngineerrrr/Back-end/internal/identity"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/logging"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/mysql"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// ExamService 协调组卷、发布考试、名单锁定与考生进入考试（对应 UC-06、UC-07、R05、S03、S05）。
type ExamService struct {
	db                 *sqlx.DB
	repo               ExamRepository
	audit              logging.AuditRepository
	trustedEnvDigest   string
	defaultAllowedLang string
}

// NewExamService 构造考试管理服务。
func NewExamService(db *sqlx.DB, repo ExamRepository, audit logging.AuditRepository, trustedEnvDigest string) *ExamService {
	return &ExamService{
		db:                 db,
		repo:               repo,
		audit:              audit,
		trustedEnvDigest:   trustedEnvDigest,
		defaultAllowedLang: `["CPP17"]`,
	}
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
		if err != nil || p.OwnerID != teacher.UserID {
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
		if err != nil || p.OwnerID != teacher.UserID {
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

// SetExamMembers 替换草稿考试的考生名单（对应 §5.3.9、§6.1 PUT /teacher/exams/{id}/members）。
func (s *ExamService) SetExamMembers(ctx context.Context, teacher *identity.AuthPrincipal, examID uint64, userIDs []uint64) error {
	if len(userIDs) == 0 {
		return fmt.Errorf("%w: exam members cannot be empty", protocol.ErrValidation)
	}
	return mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		e, err := s.repo.LockExamByID(ctx, tx, examID)
		if err != nil || e.OwnerID != teacher.UserID {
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
		if err != nil || e.OwnerID != teacher.UserID {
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
		if err != nil || p.OwnerID != teacher.UserID {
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
		if err != nil || e.OwnerID != teacher.UserID {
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

// ListExams 返回本人名单内或本人拥有的考试概要（对应 §6.1 GET /exams）。
func (s *ExamService) ListExams(ctx context.Context, principal *identity.AuthPrincipal) ([]Exam, time.Time, error) {
	dbNow, err := mysql.NowUTC(ctx, s.db)
	if err != nil {
		return nil, time.Time{}, err
	}
	exams, err := s.repo.ListExamsForUser(ctx, principal.UserID, principal.Role)
	return exams, dbNow, err
}

// GetExam 返回考试概要与服务端 UTC 时间；未开始不返回题面（对应 UC-07、§6.1 GET /exams/{id}）。
func (s *ExamService) GetExam(ctx context.Context, principal *identity.AuthPrincipal, examID uint64) (*Exam, time.Time, error) {
	dbNow, err := mysql.NowUTC(ctx, s.db)
	if err != nil {
		return nil, time.Time{}, err
	}
	e, err := s.repo.FindExamByID(ctx, examID)
	if err != nil {
		return nil, time.Time{}, protocol.ErrNotFound
	}
	if e.OwnerID != principal.UserID {
		ok, err := s.repo.IsExamMember(ctx, s.db, examID, principal.UserID)
		if err != nil || !ok {
			return nil, time.Time{}, protocol.ErrNotFound
		}
	}
	return e, dbNow, nil
}

// EnterExam 校验名单、服务端时间与状态后，幂等创建或复用唯一 exam_record 并返回试卷项（对应 UC-07、S05）。
func (s *ExamService) EnterExam(ctx context.Context, principal *identity.AuthPrincipal, examID uint64) (*ExamRecord, []PaperItem, time.Time, error) {
	var rec *ExamRecord
	var items []PaperItem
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
		eff := e.EffectiveState(dbNow)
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
	return rec, items, dbNow, err
}

// GetExamProblem 解析试卷中的固定题目版本与公开样例；未开考前对考生不可读（对应 §6.1 GET /exams/{id}/problems/{problemId}）。
func (s *ExamService) GetExamProblem(ctx context.Context, principal *identity.AuthPrincipal, examID, problemID uint64) (*ExamProblemDetail, error) {
	dbNow, err := mysql.NowUTC(ctx, s.db)
	if err != nil {
		return nil, err
	}
	e, err := s.repo.FindExamByID(ctx, examID)
	if err != nil {
		return nil, protocol.ErrNotFound
	}
	isTeacherOwner := principal.Role == protocol.RoleTeacher && e.OwnerID == principal.UserID
	if !isTeacherOwner {
		isMember, err := s.repo.IsExamMember(ctx, s.db, examID, principal.UserID)
		if err != nil || !isMember {
			return nil, protocol.ErrNotFound
		}
		eff := e.EffectiveState(dbNow)
		if eff == protocol.ExamDraft || eff == protocol.ExamScheduled || eff == protocol.ExamCanceled {
			return nil, fmt.Errorf("%w: exam problem not available before start", protocol.ErrExamNotActive)
		}
	}
	return s.repo.FindExamProblemDetail(ctx, examID, problemID)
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

// PreviewGrades 返回教师阅卷汇总、待评测数与未解决 SYSTEM_ERROR 列表（对应 UC-08、§6.1 GET /teacher/exams/{id}/grades）。
func (s *GradingService) PreviewGrades(ctx context.Context, teacher *identity.AuthPrincipal, examID uint64) (*ExamGradePreview, error) {
	dbNow, err := mysql.NowUTC(ctx, s.db)
	if err != nil {
		return nil, err
	}
	e, err := s.exams.FindExamByID(ctx, examID)
	if err != nil || e.OwnerID != teacher.UserID {
		return nil, protocol.ErrNotFound
	}
	pending, err := s.subRead.CountPendingByExam(ctx, s.db, examID)
	if err != nil {
		return nil, err
	}
	sysErrIDs, err := s.subRead.ListSystemErrorIDsByExam(ctx, s.db, examID)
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

	rows := computeGradeRows(records, items, accepted)
	return &ExamGradePreview{
		ExamID:            examID,
		State:             e.EffectiveState(dbNow),
		PendingCount:      pending,
		SystemErrorCount:  int64(len(sysErrIDs)),
		SystemErrorSubIDs: sysErrIDs,
		Rows:              rows,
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
		if err != nil || e.OwnerID != teacher.UserID {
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

// GetMyGrade 仅在考试 CLOSED 后返回本人分题明细与总分，未发布仅返回 published=false（对应 UC-09、§6.1 GET /exams/{id}/my-grade）。
func (s *GradingService) GetMyGrade(ctx context.Context, student *identity.AuthPrincipal, examID uint64) (*StudentGradeView, error) {
	e, err := s.exams.FindExamByID(ctx, examID)
	if err != nil {
		return nil, protocol.ErrNotFound
	}
	ok, err := s.exams.IsExamMember(ctx, s.db, examID, student.UserID)
	if err != nil || !ok {
		return nil, protocol.ErrNotFound
	}
	if e.State != protocol.ExamClosed {
		return &StudentGradeView{
			ExamID:    examID,
			Published: false,
		}, nil
	}
	rec, err := s.exams.FindExamRecord(ctx, s.db, examID, student.UserID)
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
	acSet := make(map[uint64]bool)
	for _, a := range accepted {
		if a.ExamRecordID == rec.ID {
			acSet[a.PaperItemID] = true
		}
	}
	itemScores := make([]ItemScore, 0, len(items))
	for _, it := range items {
		earned := "0.00"
		if acSet[it.ID] {
			earned = it.FullScore
		}
		itemScores = append(itemScores, ItemScore{
			PaperItemID: it.ID,
			Ordinal:     it.Ordinal,
			FullScore:   it.FullScore,
			EarnedScore: earned,
			Passed:      acSet[it.ID],
		})
	}
	return &StudentGradeView{
		ExamID:            examID,
		Published:         true,
		TotalScore:        rec.TotalScore,
		GradesPublishedAt: e.GradesPublishedAt,
		Items:             itemScores,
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
