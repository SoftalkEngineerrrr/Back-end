package exam

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/logging"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/mysql"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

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
func (s *GradingService) PreviewGrades(ctx context.Context, teacher *protocol.Principal, examID uint64) (*ExamGradeSummaryDTO, error) {
	dbNow, err := mysql.NowUTC(ctx, s.db)
	if err != nil {
		return nil, err
	}
	e, err := s.exams.FindExamByID(ctx, examID)
	if err != nil {
		if errors.Is(err, protocol.ErrNotFound) {
			return nil, protocol.ErrNotFound
		}
		return nil, fmt.Errorf("find exam: %w", err)
	}
	if !canManageExamOwner(teacher, e.OwnerID) {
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

	eff := e.EffectiveState(dbNow)
	published := eff == protocol.ExamClosed
	totals := computeTotalByRecord(records, items, accepted)

	return &ExamGradeSummaryDTO{
		ExamID:       strconv.FormatUint(examID, 10),
		State:        eff,
		Published:    published,
		PublishedAt:  utcTimePtr(e.GradesPublishedAt),
		MaxScore:     centsToDisplayNumber(sumPaperMaxScoreCents(items)),
		Blockers:     buildGradeBlockers(pendingIDs, sysErrIDs),
		PendingTasks: int64(len(pendingIDs)),
		SystemErrors: int64(len(sysErrIDs)),
		Rows:         buildMemberGradeRows(members, records, stats, totals, published),
	}, nil
}

// PublishGrades 锁定考试行，确认已截止、无待评测且无未解决 SYSTEM_ERROR，补建未进入者 0 分记录并发布总分（对应 S05、BR-13、BR-14）。
func (s *GradingService) PublishGrades(ctx context.Context, teacher *protocol.Principal, examID uint64) error {
	return mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		dbNow, err := mysql.NowUTC(ctx, tx)
		if err != nil {
			return err
		}
		e, err := s.exams.LockExamByID(ctx, tx, examID)
		if err != nil {
			if errors.Is(err, protocol.ErrNotFound) {
				return protocol.ErrNotFound
			}
			return fmt.Errorf("lock exam: %w", err)
		}
		if !canManageExamOwner(teacher, e.OwnerID) {
			return protocol.ErrNotFound
		}
		if err := s.checkPublishPreconditions(ctx, tx, e, dbNow); err != nil {
			return err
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
		// ISSUE-005: 按 recordID 升序更新 exam_record，避免随机 Go map 遍历顺序引发锁序死锁
		recordIDs := make([]uint64, 0, len(totals))
		for recID := range totals {
			recordIDs = append(recordIDs, recID)
		}
		sort.Slice(recordIDs, func(i, j int) bool { return recordIDs[i] < recordIDs[j] })
		for _, recID := range recordIDs {
			if err := s.exams.UpdateRecordTotalScore(ctx, tx, recID, totals[recID]); err != nil {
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

func (s *GradingService) checkPublishPreconditions(ctx context.Context, tx *sqlx.Tx, e *Exam, dbNow time.Time) error {
	eff := e.EffectiveState(dbNow)
	if eff == protocol.ExamClosed {
		return fmt.Errorf("%w: grades already published", protocol.ErrConflict)
	}
	if eff != protocol.ExamGrading {
		return fmt.Errorf("%w: exam has not ended", protocol.ErrConflict)
	}
	pending, err := s.subRead.CountPendingByExam(ctx, tx, e.ID)
	if err != nil {
		return err
	}
	if pending > 0 {
		return fmt.Errorf("%w: %d submissions still pending", protocol.ErrSystemErrorBlocksPublish, pending)
	}
	sysErrIDs, err := s.subRead.ListSystemErrorIDsByExam(ctx, tx, e.ID)
	if err != nil {
		return err
	}
	if len(sysErrIDs) > 0 {
		return fmt.Errorf("%w: unresolved SYSTEM_ERROR submissions exist", protocol.ErrSystemErrorBlocksPublish)
	}
	return nil
}

// GetMyGrade 仅在考试 CLOSED 后返回本人分题明细与总分，未发布返回 published=false（对应 UC-09、§6.1 GET /exams/{id}/my-grade）。
func (s *GradingService) GetMyGrade(ctx context.Context, student *protocol.Principal, examID uint64) (*MyGradeDTO, error) {
	e, err := s.exams.FindExamByID(ctx, examID)
	if err != nil {
		if errors.Is(err, protocol.ErrNotFound) {
			return nil, protocol.ErrNotFound
		}
		return nil, fmt.Errorf("find exam: %w", err)
	}
	ok, err := s.exams.IsExamMember(ctx, s.db, examID, student.UserID)
	if err != nil {
		return nil, fmt.Errorf("check exam member: %w", err)
	}
	if !ok || e.State == protocol.ExamDraft {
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
	maxScore := centsToDisplayNumber(sumPaperMaxScoreCents(paperItems))

	if e.State != protocol.ExamClosed {
		return &MyGradeDTO{
			ExamID:      strconv.FormatUint(examID, 10),
			ExamTitle:   e.Title,
			TotalScore:  nil,
			MaxScore:    maxScore,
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
	verdicts, err := s.subRead.ListStudentItemVerdicts(ctx, s.db, examID, student.UserID)
	if err != nil {
		return nil, err
	}

	return &MyGradeDTO{
		ExamID:      strconv.FormatUint(examID, 10),
		ExamTitle:   e.Title,
		TotalScore:  scorePtrOrZero(rec.TotalScore),
		MaxScore:    maxScore,
		PublishedAt: utcTimePtr(e.GradesPublishedAt),
		Published:   true,
		Items:       buildStudentGradeItems(rec.ID, paperItems, itemDetails, accepted, verdicts),
	}, nil
}

func buildMemberGradeRows(
	members []ExamMemberDTO,
	records []ExamRecord,
	stats []MemberSubmissionStat,
	totals map[uint64]string,
	published bool,
) []StudentGradeRowDTO {
	recByUser := make(map[uint64]ExamRecord, len(records))
	for _, rec := range records {
		recByUser[rec.UserID] = rec
	}
	statByUser := make(map[uint64]MemberSubmissionStat, len(stats))
	for _, st := range stats {
		statByUser[st.UserID] = st
	}
	rows := make([]StudentGradeRowDTO, 0, len(members))
	for _, m := range members {
		uid, err := strconv.ParseUint(m.UserID, 10, 64)
		if err != nil {
			continue
		}
		st := statByUser[uid]
		var totalPtr *float64
		if rec, ok := recByUser[uid]; ok {
			if published && rec.TotalScore != nil {
				totalPtr = scorePtrOrZero(rec.TotalScore)
			} else {
				t := totals[rec.ID]
				totalPtr = scorePtrOrZero(&t)
			}
		} else {
			totalPtr = scorePtrOrZero(nil)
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
	return rows
}

func buildGradeBlockers(pendingIDs, sysErrIDs []uint64) []GradeBlockerDTO {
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
	return blockers
}

func buildStudentGradeItems(
	recordID uint64,
	paperItems []PaperItem,
	itemDetails []PaperItemDetailDTO,
	accepted []AcceptedRecordItem,
	verdicts []StudentItemVerdict,
) []GradeItemDTO {
	itemIDByOrdinal := make(map[uint16]uint64, len(paperItems))
	for _, it := range paperItems {
		itemIDByOrdinal[it.Ordinal] = it.ID
	}
	acSet := make(map[uint64]bool)
	for _, a := range accepted {
		if a.ExamRecordID == recordID {
			acSet[a.PaperItemID] = true
		}
	}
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
	return gradeItems
}

func sumPaperMaxScoreCents(items []PaperItem) int64 {
	var total int64
	for _, it := range items {
		total += parseScoreCents(it.FullScore)
	}
	return total
}

func scorePtrOrZero(raw *string) *float64 {
	v := 0.0
	if raw != nil {
		v = centsToDisplayNumber(parseScoreCents(*raw))
	}
	return &v
}

func utcTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// parseScoreCents 将 DECIMAL(8,2) 字符串转为整数分，正确处理 -0.xx 负数，避免 float64（对应 §4.2、ISSUE-026）。
func parseScoreCents(s string) int64 {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return 0
	}
	neg := false
	if strings.HasPrefix(trimmed, "-") {
		neg = true
		trimmed = trimmed[1:]
	} else if strings.HasPrefix(trimmed, "+") {
		trimmed = trimmed[1:]
	}
	parts := strings.SplitN(trimmed, ".", 2)
	whole, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || whole < 0 {
		return 0
	}
	var frac int64
	if len(parts) == 2 {
		f := parts[1]
		if len(f) == 1 {
			f += "0"
		} else if len(f) > 2 {
			f = f[:2]
		}
		if f != "" {
			parsedFrac, err := strconv.ParseInt(f, 10, 64)
			if err != nil || parsedFrac < 0 {
				return 0
			}
			frac = parsedFrac
		}
	}
	total := whole*100 + frac
	if neg {
		return -total
	}
	return total
}

func formatCents(cents int64) string {
	if cents < 0 {
		abs := -cents
		return fmt.Sprintf("-%d.%02d", abs/100, abs%100)
	}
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
