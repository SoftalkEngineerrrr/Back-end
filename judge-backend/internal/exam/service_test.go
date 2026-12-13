package exam

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

func TestFlexibleDecimalScore_StrictValidation(t *testing.T) {
	valid := []struct {
		raw  string
		want string
	}{
		{`"50"`, "50.00"},
		{`"50.5"`, "50.50"},
		{`"50.25"`, "50.25"},
		{`1000`, "1000.00"},
		{`0.01`, "0.01"},
	}
	for _, tc := range valid {
		var s FlexibleDecimalScore
		if err := json.Unmarshal([]byte(tc.raw), &s); err != nil {
			t.Fatalf("expected valid score %s, got err=%v", tc.raw, err)
		}
		if string(s) != tc.want {
			t.Errorf("score %s -> %q, want %q", tc.raw, s, tc.want)
		}
	}

	// ISSUE-026: reject >2 decimals, plus signs, negative numbers, trailing dots, out of range
	invalid := []string{`"50.129"`, `"50.+5"`, `"+50"`, `"-10"`, `"50."`, `"0"`, `"1000.01"`, `"1e2"`, `""`}
	for _, raw := range invalid {
		var s FlexibleDecimalScore
		if err := json.Unmarshal([]byte(raw), &s); err == nil {
			t.Errorf("expected invalid score %s to fail, got %q", raw, s)
		}
	}
}

type stubExamRepo struct {
	ExamRepository
	exam   *Exam
	audits []PaperProblemAudit
	member bool
}

func (s *stubExamRepo) FindExamByID(_ context.Context, _ uint64) (*Exam, error) {
	if s.exam == nil {
		return nil, protocol.ErrNotFound
	}
	return s.exam, nil
}
func (s *stubExamRepo) IsExamMember(_ context.Context, _ sqlx.QueryerContext, _, _ uint64) (bool, error) {
	return s.member, nil
}
func (s *stubExamRepo) ListPaperProblemAudits(_ context.Context, _ sqlx.QueryerContext, _ uint64) ([]PaperProblemAudit, error) {
	return s.audits, nil
}

func TestUpdatePaperItems_RejectsTotalScoreOverflowAndDuplicates(t *testing.T) {
	svc := NewExamService(nil, &stubExamRepo{}, nil, nil, "env")
	teacher := &protocol.Principal{UserID: 2, Role: protocol.RoleTeacher}

	// ISSUE-006: 11 items * 1000 = 11000 > 10000 -> 422 before touching DB
	var overItems []PaperItem
	for i := uint16(1); i <= 11; i++ {
		overItems = append(overItems, PaperItem{ProblemVersionID: uint64(i), Ordinal: i, FullScore: "1000.00"})
	}
	if err := svc.UpdatePaperItems(context.Background(), teacher, 1, 0, overItems); !errors.Is(err, protocol.ErrValidation) {
		t.Fatalf("total score > 10000 err = %v, want ErrValidation", err)
	}

	// ISSUE-004: duplicate ordinal -> 422
	dupOrd := []PaperItem{
		{ProblemVersionID: 1, Ordinal: 1, FullScore: "50.00"},
		{ProblemVersionID: 2, Ordinal: 1, FullScore: "50.00"},
	}
	if err := svc.UpdatePaperItems(context.Background(), teacher, 1, 0, dupOrd); !errors.Is(err, protocol.ErrValidation) {
		t.Fatalf("duplicate ordinal err = %v, want ErrValidation", err)
	}
}

func TestCollectPaperPublishIssues_IDOR_TotalScore_PublicWarn(t *testing.T) {
	repo := &stubExamRepo{
		audits: []PaperProblemAudit{
			// Teacher 2 owns problem 1 (PUBLIC) -> warn PUBLIC_PROBLEM_IN_EXAM
			{ProblemVersionID: 10, ProblemID: 1, OwnerID: 2, Visibility: protocol.VisibilityPublic, ProblemStatus: protocol.ProblemActive, VersionStatus: protocol.VersionReady, FullScore: "6000.00"},
			// Teacher 99's PRIVATE problem -> error INACCESSIBLE_PROBLEM, plus total=12000 -> TOTAL_SCORE_EXCEEDED
			{ProblemVersionID: 20, ProblemID: 2, OwnerID: 99, Visibility: protocol.VisibilityPrivate, ProblemStatus: protocol.ProblemActive, VersionStatus: protocol.VersionReady, FullScore: "6000.00"},
		},
	}
	svc := NewExamService(nil, repo, nil, nil, "env")
	issues, err := svc.collectPaperPublishIssues(context.Background(), &protocol.Principal{UserID: 2, Role: protocol.RoleTeacher}, 1)
	if err != nil {
		t.Fatalf("collectPaperPublishIssues: %v", err)
	}
	codes := map[string]string{}
	for _, iss := range issues {
		codes[iss.Code] = iss.Level
	}
	if codes["INACCESSIBLE_PROBLEM"] != "error" {
		t.Errorf("expected INACCESSIBLE_PROBLEM error, got %+v", codes)
	}
	if codes["TOTAL_SCORE_EXCEEDED"] != "error" {
		t.Errorf("expected TOTAL_SCORE_EXCEEDED error, got %+v", codes)
	}
	if codes["PUBLIC_PROBLEM_IN_EXAM"] != "warn" {
		t.Errorf("expected PUBLIC_PROBLEM_IN_EXAM warn, got %+v", codes)
	}
}

func TestGetMyGrade_BlocksDraftExamForMember(t *testing.T) {
	repo := &stubExamRepo{
		exam: &Exam{
			ID:      5,
			OwnerID: 2,
			State:   protocol.ExamDraft,
			StartAt: time.Now().UTC().Add(time.Hour),
			EndAt:   time.Now().UTC().Add(2 * time.Hour),
		},
		member: true,
	}
	grading := NewGradingService(nil, repo, nil, nil)
	_, err := grading.GetMyGrade(context.Background(), &protocol.Principal{UserID: 10, Role: protocol.RoleStudent}, 5)
	if !errors.Is(err, protocol.ErrNotFound) {
		t.Fatalf("GetMyGrade on DRAFT exam err = %v, want ErrNotFound", err)
	}
}
