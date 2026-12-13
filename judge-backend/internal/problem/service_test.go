package problem

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/artifact"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

type stubProblemRepo struct {
	ProblemRepository
	version  *ProblemVersion
	problem  *Problem
	reverted bool
	readied  bool
}

func (s *stubProblemRepo) FindVersionByID(_ context.Context, _ uint64) (*ProblemVersion, *Problem, error) {
	if s.version == nil {
		return nil, nil, protocol.ErrNotFound
	}
	return s.version, s.problem, nil
}
func (s *stubProblemRepo) LockVersionByID(_ context.Context, _ *sqlx.Tx, _ uint64) (*ProblemVersion, *Problem, error) {
	return s.version, s.problem, nil
}
func (s *stubProblemRepo) MarkVersionReady(_ context.Context, _ *sqlx.Tx, _ uint64, _ string, _ time.Time) (bool, error) {
	s.readied = true
	return true, nil
}
func (s *stubProblemRepo) RevertVersionToDraft(_ context.Context, _ *sqlx.Tx, _ uint64) error {
	s.reverted = true
	return nil
}

func TestOnValidationFinished_IgnoresStaleSubmissionAndHash(t *testing.T) {
	subID := uint64(200)
	hash := "hash-current"
	repo := &stubProblemRepo{
		version: &ProblemVersion{
			ID:                     10,
			Status:                 protocol.VersionValidating,
			ValidationSubmissionID: &subID,
			ContentHash:            &hash,
		},
		problem: &Problem{ID: 1, OwnerID: 2},
	}
	svc := NewReferenceValidationService(nil, repo, nil)
	now := time.Now().UTC()

	// ISSUE-009: Stale submission #100 (WA) must NOT revert version validating #200 back to DRAFT
	if err := svc.OnValidationFinished(context.Background(), nil, 10, 100, "hash-old", protocol.VerdictWA, now); err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if repo.reverted || repo.readied {
		t.Fatalf("stale submission #100 mutated state: reverted=%v readied=%v", repo.reverted, repo.readied)
	}

	// ISSUE-009: Same submission #200 with mismatched hash must NOT revert to DRAFT
	if err := svc.OnValidationFinished(context.Background(), nil, 10, 200, "hash-stale", protocol.VerdictAC, now); err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if repo.reverted || repo.readied {
		t.Fatalf("mismatched hash mutated state: reverted=%v readied=%v", repo.reverted, repo.readied)
	}

	// Matching submission #200 + matching hash + AC -> marks READY
	if err := svc.OnValidationFinished(context.Background(), nil, 10, 200, hash, protocol.VerdictAC, now); err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !repo.readied || repo.reverted {
		t.Fatalf("expected READY, got readied=%v reverted=%v", repo.readied, repo.reverted)
	}
}

func TestUploadTestCase_PrecheckPreventsDiskWriteOnUnauthorizedOrReady(t *testing.T) {
	artDir := t.TempDir()
	store, err := artifact.NewLocalFSStore(artDir)
	if err != nil {
		t.Fatalf("NewLocalFSStore: %v", err)
	}
	repo := &stubProblemRepo{
		version: &ProblemVersion{ID: 10, ProblemID: 1, Status: protocol.VersionReady},
		problem: &Problem{ID: 1, OwnerID: 2},
	}
	svc := NewProblemService(nil, repo, store, nil)

	// 1. Unauthorized teacher B -> 404 and zero files written (ISSUE-012)
	_, err = svc.UploadTestCaseSide(context.Background(), &protocol.Principal{UserID: 99, Role: protocol.RoleTeacher}, 10, 1, true, protocol.ArtifactInput, "secret")
	if !errors.Is(err, protocol.ErrNotFound) {
		t.Fatalf("unauthorized upload err = %v, want ErrNotFound", err)
	}
	// 2. Owner teacher on READY version -> 409 and zero files written
	_, err = svc.UploadTestCaseSide(context.Background(), &protocol.Principal{UserID: 2, Role: protocol.RoleTeacher}, 10, 1, true, protocol.ArtifactInput, "secret")
	if !errors.Is(err, protocol.ErrConflict) {
		t.Fatalf("READY version upload err = %v, want ErrConflict", err)
	}

	tmpEntries, _ := os.ReadDir(filepath.Join(artDir, "tmp"))
	objEntries, _ := os.ReadDir(filepath.Join(artDir, "objects"))
	if len(tmpEntries) != 0 || len(objEntries) != 0 {
		t.Fatalf("expected zero files written before authz/status check, got tmp=%d objects=%d", len(tmpEntries), len(objEntries))
	}
}
