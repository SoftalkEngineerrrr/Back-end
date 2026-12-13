package httpx

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/logging"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

func init() {
	gin.SetMode(gin.TestMode)
}

func TestParsePage(t *testing.T) {
	tests := []struct {
		name     string
		query    string
		wantPage int
		wantSize int
	}{
		{"defaults when empty", "", DefaultPage, DefaultPageSize},
		{"valid values", "page=3&size=50", 3, 50},
		{"max size boundary", "page=1&size=100", 1, 100},
		{"negative page and oversize", "page=-2&size=101", DefaultPage, DefaultPageSize},
		{"zero values", "page=0&size=0", DefaultPage, DefaultPageSize},
		{"non-numeric values", "page=abc&size=xyz", DefaultPage, DefaultPageSize},
		{"oversize page clamped to MaxPage", "page=9999999&size=20", MaxPage, 20},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodGet, "/items?"+tc.query, nil)

			gotPage, gotSize := ParsePage(c)
			if gotPage != tc.wantPage || gotSize != tc.wantSize {
				t.Errorf("ParsePage(%q) = (%d, %d), want (%d, %d)", tc.query, gotPage, gotSize, tc.wantPage, tc.wantSize)
			}
		})
	}
}

func TestPathUint64(t *testing.T) {
	tests := []struct {
		name    string
		param   string
		wantID  uint64
		wantErr bool
	}{
		{"valid positive", "42", 42, false},
		{"valid zero", "0", 0, false},
		{"negative fails", "-1", 0, true},
		{"non-numeric fails", "abc", 0, true},
		{"empty fails", "", 0, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Params = gin.Params{{Key: "id", Value: tc.param}}

			got, err := PathUint64(c, "id")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for param %q, got id=%d", tc.param, got)
				}
				status, code, _, _ := protocol.MapErrorToHTTP(err)
				if status != http.StatusUnprocessableEntity || code != "VALIDATION_ERROR" {
					t.Errorf("mapped error = (%d, %s), want (422, VALIDATION_ERROR)", status, code)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.wantID {
				t.Errorf("got %d, want %d", got, tc.wantID)
			}
		})
	}
}

func TestRespondError(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/submissions", nil)
	req = req.WithContext(logging.WithRequestID(req.Context(), "req-test-123"))
	c.Request = req

	RespondError(c, protocol.ErrRateLimited)

	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusTooManyRequests)
	}
	if got := w.Header().Get("Retry-After"); got != "2" {
		t.Errorf("Retry-After = %q, want %q", got, "2")
	}
	var body protocol.ErrorResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if body.Code != "RATE_LIMITED" || body.RequestID != "req-test-123" {
		t.Errorf("unexpected body: %+v", body)
	}
}

func TestPrincipalContextRoundTrip(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)

	if p, ok := PrincipalFromGin(c); ok || p != nil {
		t.Fatalf("expected no principal initially, got %+v (%v)", p, ok)
	}
	want := &Principal{UserID: 7, Username: "alice", Role: protocol.RoleTeacher}
	SetPrincipal(c, want)
	got, ok := PrincipalFromGin(c)
	if !ok || got == nil || got.UserID != want.UserID || got.Role != want.Role {
		t.Fatalf("PrincipalFromGin = %+v (%v), want %+v", got, ok, want)
	}
}
