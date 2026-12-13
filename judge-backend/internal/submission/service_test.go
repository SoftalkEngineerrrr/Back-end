package submission

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

type stubSubRepo struct {
	SubmissionRepository
	detail     *SubmissionViewRecord
	lockCalled bool
}

func (s *stubSubRepo) FindByUserAndKey(_ context.Context, _ sqlx.QueryerContext, _ uint64, _ string) (*Submission, error) {
	return nil, protocol.ErrNotFound
}
func (s *stubSubRepo) LockUserAndGuardForSubmit(_ context.Context, _ *sqlx.Tx, _ uint64) (*time.Time, int, int, int, error) {
	s.lockCalled = true
	return nil, 0, 200, 0, nil
}
func (s *stubSubRepo) FindViewDetail(_ context.Context, _ uint64) (*SubmissionViewRecord, error) {
	if s.detail == nil {
		return nil, protocol.ErrNotFound
	}
	return s.detail, nil
}

func TestSubmit_D1ValidationRunsBeforeDBLock(t *testing.T) {
	repo := &stubSubRepo{}
	svc := NewSubmissionService(nil, repo, nil, "env")
	key := uuid.NewString()

	// ISSUE-015: Empty source, oversize source, invalid language must fail with 422 before hitting DB/system_guard
	badCmds := []SubmitCommand{
		{ProblemID: 1, Language: protocol.LangCPP17, SourceCode: "   "},
		{ProblemID: 1, Language: protocol.LangCPP17, SourceCode: strings.Repeat("a", protocol.MaxSourceCodeBytes+1)},
		{ProblemID: 1, Language: protocol.Language("GO"), SourceCode: "package main"},
	}
	for _, cmd := range badCmds {
		_, err := svc.Submit(context.Background(), 1, cmd, key)
		if !errors.Is(err, protocol.ErrValidation) {
			t.Fatalf("expected ErrValidation for %+v, got %v", cmd.Language, err)
		}
		if repo.lockCalled {
			t.Fatal("LockUserAndGuardForSubmit must not be called for invalid D1 payload")
		}
	}
}

func TestQuerySubmission_RedactsWorkerTopologyForStudent(t *testing.T) {
	workerID := "worker-docker-1"
	infraErr := "ISOLATE_INIT_FAILED"
	leaseUntil := time.Now().UTC().Add(30 * time.Second)
	repo := &stubSubRepo{
		detail: &SubmissionViewRecord{
			Submission: Submission{
				ID:          42,
				UserID:      10,
				ContextType: protocol.ContextPractice,
				Language:    protocol.LangCPP17,
				SourceCode:  "int main(){}",
				Status:      protocol.SubmissionFinished,
				AcceptedAt:  time.Now().UTC(),
				UpdatedAt:   time.Now().UTC(),
			},
			ProblemID:    1,
			ProblemTitle: "A+B",
			Attempts: []AttemptView{
				{
					AttemptNo:      1,
					Status:         protocol.AttemptInfraFailed,
					WorkerID:       &workerID,
					LeaseUntil:     &leaseUntil,
					InfraErrorCode: &infraErr,
				},
			},
		},
	}
	qSvc := NewAuthorizedQueryService(repo, nil)

	// ISSUE-028: Student view must strip workerId, leaseUntil, infraErrorCode
	stuView, err := qSvc.QuerySubmission(context.Background(), &protocol.Principal{UserID: 10, Role: protocol.RoleStudent}, 42)
	if err != nil {
		t.Fatalf("student QuerySubmission: %v", err)
	}
	if len(stuView.Attempts) != 1 || stuView.Attempts[0].WorkerID != nil || stuView.Attempts[0].LeaseUntil != nil || stuView.Attempts[0].InfraErrorCode != nil {
		t.Fatalf("expected redacted attempt fields for student, got %+v", stuView.Attempts[0])
	}

	// Admin view preserves internal ops fields
	admView, err := qSvc.QuerySubmission(context.Background(), &protocol.Principal{UserID: 1, Role: protocol.RoleAdmin}, 42)
	if err != nil {
		t.Fatalf("admin QuerySubmission: %v", err)
	}
	if admView.Attempts[0].WorkerID == nil || *admView.Attempts[0].WorkerID != workerID || admView.Attempts[0].InfraErrorCode == nil {
		t.Fatalf("expected full ops fields for admin, got %+v", admView.Attempts[0])
	}
}
