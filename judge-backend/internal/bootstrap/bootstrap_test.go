package bootstrap

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/logging"
)

func init() {
	gin.SetMode(gin.TestMode)
}

func TestRequestIDMiddleware_StrictUUID(t *testing.T) {
	logger := logging.NewLogger(io.Discard, 0)
	r := newBaseRouter(logger, nil)
	r.GET("/ping", func(c *gin.Context) {
		c.String(http.StatusOK, logging.RequestIDFromContext(c.Request.Context()))
	})

	// 1. Oversized / non-UUID X-Request-Id must be replaced with valid 36-char UUID (ISSUE-013)
	for _, bad := range []string{strings.Repeat("a", 80), "中文请求ID", "not-a-uuid", ""} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/ping", nil)
		if bad != "" {
			req.Header.Set("X-Request-Id", bad)
		}
		r.ServeHTTP(w, req)
		got := w.Header().Get("X-Request-Id")
		if len(got) != 36 {
			t.Fatalf("for input %q, X-Request-Id=%q len=%d, want 36", bad, got, len(got))
		}
		if _, err := uuid.Parse(got); err != nil {
			t.Fatalf("for input %q, X-Request-Id=%q is not valid uuid: %v", bad, got, err)
		}
	}

	// 2. Valid UUID is preserved and normalized
	valid := uuid.NewString()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/ping", nil)
	req.Header.Set("X-Request-Id", strings.ToUpper(valid))
	r.ServeHTTP(w, req)
	if got := w.Header().Get("X-Request-Id"); got != valid {
		t.Fatalf("valid uuid got %q, want %q", got, valid)
	}
}

func TestAPIConfigValidate(t *testing.T) {
	if err := (APIConfig{}).Validate(); err == nil {
		t.Fatal("expected error for empty APIConfig")
	}
	valid := APIConfig{
		MySQLDSN:           "user:pass@tcp(127.0.0.1:3306)/oj",
		CSRFSecret:         "secret-csrf-1234",
		WorkerServiceToken: "secret-worker-1234",
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("expected valid APIConfig, got %v", err)
	}
}

func TestMaxBodyBytesMiddleware(t *testing.T) {
	logger := logging.NewLogger(io.Discard, 0)
	r := newBaseRouter(logger, nil)
	r.Use(maxBodyBytesMiddleware(16))
	r.POST("/upload", func(c *gin.Context) {
		if _, err := io.ReadAll(c.Request.Body); err != nil {
			c.Status(http.StatusRequestEntityTooLarge)
			return
		}
		c.Status(http.StatusOK)
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/upload", bytes.NewReader([]byte(strings.Repeat("x", 32))))
	r.ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize body status = %d, want 413", w.Code)
	}
}
