package protocol

import (
	"errors"
	"fmt"
	"net/http"
)

// 业务领域通用哨兵错误，由 Handler 层统一映射为 HTTP 状态码（对应 §4.2、§6.1）。
var (
	ErrUnauthorized             = errors.New("unauthorized")
	ErrForbidden                = errors.New("forbidden")
	ErrNotFound                 = errors.New("not found")
	ErrConflict                 = errors.New("conflict")
	ErrIdempotencyConflict      = errors.New("idempotency key conflict with different payload")
	ErrValidation               = errors.New("validation failed")
	ErrRateLimited              = errors.New("rate limit exceeded")
	ErrCapacityExceeded         = errors.New("system pending capacity exceeded")
	ErrExamNotActive            = errors.New("exam is not in active window")
	ErrStaleLease               = errors.New("stale or expired lease token")
	ErrInvalidTransition        = errors.New("invalid state transition")
	ErrSystemErrorBlocksPublish = errors.New("unresolved system error or pending tasks block grade publish")
)

// AppError 为携带稳定业务错误码与 HTTP 状态码的结构化错误（对应 §6.1）。
type AppError struct {
	HTTPStatus int
	Code       string
	Message    string
	RetryAfter int // 仅 429 时可选使用（对应 §6.1）
	Err        error
}

// Error 返回带业务错误码与消息的字符串表示。
func (e *AppError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %s (%v)", e.Code, e.Message, e.Err)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// Unwrap 返回被包装的底层错误，支持 errors.Is/errors.As 链路匹配。
func (e *AppError) Unwrap() error {
	return e.Err
}

// NewAppError 构造结构化业务错误。
func NewAppError(httpStatus int, code, message string, err error) *AppError {
	return &AppError{
		HTTPStatus: httpStatus,
		Code:       code,
		Message:    message,
		Err:        err,
	}
}

// ErrorResponse 为 REST API 统一 JSON 错误响应格式（对应 §6.1）。
type ErrorResponse struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"requestId"`
}

// MapErrorToHTTP 将领域错误映射为标准 HTTP 状态码与业务错误码（对应 §4.2、§6.1）。
func MapErrorToHTTP(err error) (status int, code, message string, retryAfter int) {
	var appErr *AppError
	if errors.As(err, &appErr) {
		return appErr.HTTPStatus, appErr.Code, appErr.Message, appErr.RetryAfter
	}
	switch {
	case errors.Is(err, ErrUnauthorized):
		return http.StatusUnauthorized, "UNAUTHORIZED", "authentication required", 0
	case errors.Is(err, ErrForbidden):
		return http.StatusForbidden, "FORBIDDEN", "permission denied", 0
	case errors.Is(err, ErrNotFound):
		return http.StatusNotFound, "NOT_FOUND", "resource not found", 0
	case errors.Is(err, ErrIdempotencyConflict):
		return http.StatusConflict, "IDEMPOTENCY_CONFLICT", "idempotency key reused with different payload", 0
	case errors.Is(err, ErrExamNotActive):
		return http.StatusConflict, "EXAM_NOT_ACTIVE", ErrExamNotActive.Error(), 0
	case errors.Is(err, ErrSystemErrorBlocksPublish):
		return http.StatusConflict, "PUBLISH_BLOCKED", ErrSystemErrorBlocksPublish.Error(), 0
	case errors.Is(err, ErrInvalidTransition):
		return http.StatusConflict, "CONFLICT", ErrInvalidTransition.Error(), 0
	case errors.Is(err, ErrConflict):
		return http.StatusConflict, "CONFLICT", ErrConflict.Error(), 0
	case errors.Is(err, ErrValidation):
		return http.StatusUnprocessableEntity, "VALIDATION_ERROR", ErrValidation.Error(), 0
	case errors.Is(err, ErrRateLimited):
		return http.StatusTooManyRequests, "RATE_LIMITED", "too many pending submissions or requests", 2
	case errors.Is(err, ErrCapacityExceeded):
		return http.StatusTooManyRequests, "CAPACITY_EXCEEDED", "system pending queue capacity reached", 5
	case errors.Is(err, ErrStaleLease):
		return http.StatusConflict, "STALE_LEASE", "lease token is invalid or expired", 0
	default:
		return http.StatusInternalServerError, "INTERNAL_ERROR", "internal server error", 0
	}
}
