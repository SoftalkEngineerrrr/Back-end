package judge

import (
	"testing"
	"time"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

func TestHashLeaseToken_Deterministic(t *testing.T) {
	h1 := HashLeaseToken("lease-token-abc")
	h2 := HashLeaseToken("lease-token-abc")
	h3 := HashLeaseToken("lease-token-xyz")
	if len(h1) != 64 || h1 != h2 || h1 == h3 {
		t.Fatalf("unexpected HashLeaseToken behavior: h1=%q h2=%q h3=%q", h1, h2, h3)
	}
}

func TestJudgeAttempt_ClaimAndExpire(t *testing.T) {
	now := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	until := now.Add(30 * time.Second)
	tokenHash := HashLeaseToken("raw-token")

	a := JudgeAttempt{ID: 1, Status: protocol.AttemptCreated}
	if err := a.Claim("worker-1", tokenHash, until, now); err != nil {
		t.Fatalf("Claim() failed: %v", err)
	}
	if a.Status != protocol.AttemptLeased {
		t.Fatalf("status = %v, want LEASED", a.Status)
	}
	if err := a.Claim("worker-2", tokenHash, until, now); err == nil {
		t.Fatal("duplicate Claim() should fail")
	}
	if err := a.Expire(until); err != nil {
		t.Fatalf("Expire() failed: %v", err)
	}
	if a.Status != protocol.AttemptExpired {
		t.Fatalf("status = %v, want EXPIRED", a.Status)
	}
	if err := a.Expire(until); err == nil {
		t.Fatal("Expire() on EXPIRED attempt should fail")
	}
}
