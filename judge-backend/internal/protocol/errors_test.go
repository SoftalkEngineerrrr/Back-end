package protocol

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestMapErrorToHTTP(t *testing.T) {
	customAppErr := &AppError{
		HTTPStatus: http.StatusTeapot,
		Code:       "CUSTOM_CODE",
		Message:    "user facing message",
		RetryAfter: 7,
		Err:        errors.New("internal db secret"),
	}

	tests := []struct {
		name           string
		err            error
		wantStatus     int
		wantCode       string
		wantMessage    string
		wantRetryAfter int
		forbidSubstr   string
	}{
		{
			name:           "AppError returns explicit fields without internal err",
			err:            customAppErr,
			wantStatus:     http.StatusTeapot,
			wantCode:       "CUSTOM_CODE",
			wantMessage:    "user facing message",
			wantRetryAfter: 7,
			forbidSubstr:   "internal db secret",
		},
		{
			name:        "ErrUnauthorized",
			err:         fmt.Errorf("%w: bad password", ErrUnauthorized),
			wantStatus:  http.StatusUnauthorized,
			wantCode:    "UNAUTHORIZED",
			wantMessage: "authentication required",
		},
		{
			name:        "ErrForbidden",
			err:         ErrForbidden,
			wantStatus:  http.StatusForbidden,
			wantCode:    "FORBIDDEN",
			wantMessage: "permission denied",
		},
		{
			name:        "ErrNotFound",
			err:         ErrNotFound,
			wantStatus:  http.StatusNotFound,
			wantCode:    "NOT_FOUND",
			wantMessage: "resource not found",
		},
		{
			name:        "ErrIdempotencyConflict",
			err:         ErrIdempotencyConflict,
			wantStatus:  http.StatusConflict,
			wantCode:    "IDEMPOTENCY_CONFLICT",
			wantMessage: "idempotency key reused with different payload",
		},
		{
			name:         "ErrExamNotActive strips wrap chain",
			err:          fmt.Errorf("%w: internal state detail", ErrExamNotActive),
			wantStatus:   http.StatusConflict,
			wantCode:     "EXAM_NOT_ACTIVE",
			wantMessage:  ErrExamNotActive.Error(),
			forbidSubstr: "internal state detail",
		},
		{
			name:         "ErrSystemErrorBlocksPublish strips wrap chain",
			err:          fmt.Errorf("%w: 3 pending", ErrSystemErrorBlocksPublish),
			wantStatus:   http.StatusConflict,
			wantCode:     "PUBLISH_BLOCKED",
			wantMessage:  ErrSystemErrorBlocksPublish.Error(),
			forbidSubstr: "3 pending",
		},
		{
			name:         "ErrConflict strips wrap chain",
			err:          fmt.Errorf("%w: mysql deadlock", ErrConflict),
			wantStatus:   http.StatusConflict,
			wantCode:     "CONFLICT",
			wantMessage:  ErrConflict.Error(),
			forbidSubstr: "mysql deadlock",
		},
		{
			name:         "ErrInvalidTransition strips wrap chain",
			err:          fmt.Errorf("%w: bad edge", ErrInvalidTransition),
			wantStatus:   http.StatusConflict,
			wantCode:     "CONFLICT",
			wantMessage:  ErrInvalidTransition.Error(),
			forbidSubstr: "bad edge",
		},
		{
			name:         "ErrValidation strips wrap chain",
			err:          fmt.Errorf("%w: sql driver err", ErrValidation),
			wantStatus:   http.StatusUnprocessableEntity,
			wantCode:     "VALIDATION_ERROR",
			wantMessage:  ErrValidation.Error(),
			forbidSubstr: "sql driver err",
		},
		{
			name:           "ErrRateLimited sets Retry-After 2",
			err:            ErrRateLimited,
			wantStatus:     http.StatusTooManyRequests,
			wantCode:       "RATE_LIMITED",
			wantMessage:    "too many pending submissions or requests",
			wantRetryAfter: 2,
		},
		{
			name:           "ErrCapacityExceeded sets Retry-After 5",
			err:            ErrCapacityExceeded,
			wantStatus:     http.StatusTooManyRequests,
			wantCode:       "CAPACITY_EXCEEDED",
			wantMessage:    "system pending queue capacity reached",
			wantRetryAfter: 5,
		},
		{
			name:        "ErrStaleLease",
			err:         ErrStaleLease,
			wantStatus:  http.StatusConflict,
			wantCode:    "STALE_LEASE",
			wantMessage: "lease token is invalid or expired",
		},
		{
			name:         "Unknown error maps to 500 without leaking detail",
			err:          errors.New("dial tcp 10.0.0.1:3306: connection refused"),
			wantStatus:   http.StatusInternalServerError,
			wantCode:     "INTERNAL_ERROR",
			wantMessage:  "internal server error",
			forbidSubstr: "10.0.0.1",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status, code, msg, retry := MapErrorToHTTP(tc.err)
			if status != tc.wantStatus {
				t.Errorf("status = %d, want %d", status, tc.wantStatus)
			}
			if code != tc.wantCode {
				t.Errorf("code = %q, want %q", code, tc.wantCode)
			}
			if msg != tc.wantMessage {
				t.Errorf("message = %q, want %q", msg, tc.wantMessage)
			}
			if retry != tc.wantRetryAfter {
				t.Errorf("retryAfter = %d, want %d", retry, tc.wantRetryAfter)
			}
			if tc.forbidSubstr != "" && strings.Contains(msg, tc.forbidSubstr) {
				t.Errorf("message %q leaked internal substring %q", msg, tc.forbidSubstr)
			}
		})
	}
}

func TestParseAllowedLanguagesAndExamWindow(t *testing.T) {
	gotValid := ParseAllowedLanguages(DefaultAllowedLanguagesJSON())
	if len(gotValid) != len(AllLanguages()) {
		t.Fatalf("ParseAllowedLanguages(default) len = %d, want %d", len(gotValid), len(AllLanguages()))
	}
	for _, raw := range []string{"", "[]", "not-json"} {
		got := ParseAllowedLanguages(raw)
		if len(got) != 1 || got[0] != LangCPP17 {
			t.Errorf("ParseAllowedLanguages(%q) = %v, want [CPP17]", raw, got)
		}
	}

	start := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	end := start.Add(2 * time.Hour)
	if IsExamSubmissionWindowOpen(ExamScheduled, start, end, start.Add(-time.Millisecond)) {
		t.Error("expected window closed before start")
	}
	if !IsExamSubmissionWindowOpen(ExamScheduled, start, end, start) {
		t.Error("expected window open at exact start")
	}
	if !IsExamSubmissionWindowOpen(ExamScheduled, start, end, end.Add(-time.Millisecond)) {
		t.Error("expected window open 1ms before end")
	}
	if IsExamSubmissionWindowOpen(ExamScheduled, start, end, end) {
		t.Error("expected window closed at exact end")
	}
	if IsExamSubmissionWindowOpen(ExamDraft, start, end, start.Add(time.Minute)) {
		t.Error("expected DRAFT exam window closed")
	}
}
