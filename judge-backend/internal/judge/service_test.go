package judge

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/SoftalkEngineerrrr/Back-end/internal/httpx"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

func TestJudgeCoordinator_RejectsInvalidVerdictAndPhase(t *testing.T) {
	coord := NewJudgeCoordinator(nil, nil, nil, nil)

	// ISSUE-010: SYSTEM_ERROR must never be accepted on /result
	_, err := coord.Complete(context.Background(), 1, protocol.ResultReportRequest{
		LeaseToken: "tok",
		Verdict:    protocol.VerdictSystemError,
		ReportHash: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	})
	if !errors.Is(err, protocol.ErrValidation) {
		t.Fatalf("Complete(SYSTEM_ERROR) err = %v, want ErrValidation", err)
	}

	// Unknown phase rejected before DB query
	if err := coord.UpdatePhase(context.Background(), 1, "tok", protocol.JudgePhase("HACKING")); !errors.Is(err, protocol.ErrValidation) {
		t.Fatalf("UpdatePhase(HACKING) err = %v, want ErrValidation", err)
	}
}

func TestAdminRecover_RequiresValidIdempotencyKeyAndReason(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recSvc := NewRecoveryService(nil, nil, nil, nil, nil)
	h := NewAdminJudgeHandler(recSvc)
	r := gin.New()
	r.POST("/api/v1/admin/submissions/:id/recover", func(c *gin.Context) {
		httpx.SetPrincipal(c, &httpx.Principal{UserID: 1, Role: protocol.RoleAdmin})
		h.RecoverSubmission(c)
	})

	// ISSUE-008: missing Idempotency-Key -> 422
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/submissions/10/recover", bytes.NewReader([]byte(`{"reason":"worker crashed"}`)))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("missing Idempotency-Key status = %d, want 422", w.Code)
	}

	// Invalid UUID Idempotency-Key -> 422
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/v1/admin/submissions/10/recover", bytes.NewReader([]byte(`{"reason":"worker crashed"}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "not-a-uuid")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid Idempotency-Key status = %d, want 422", w.Code)
	}
}
