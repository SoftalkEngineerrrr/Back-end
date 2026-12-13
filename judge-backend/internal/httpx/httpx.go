package httpx

import (
	"fmt"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/logging"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

const (
	// DefaultPage 默认分页页码（§6.1）。
	DefaultPage = 1
	// MaxPage 分页页码上限，防止大偏移量导致整数溢出或全表慢查询（ISSUE-029）。
	MaxPage = 10000
	// DefaultPageSize 默认每页条数（§6.1）。
	DefaultPageSize = 20
	// MaxPageSize 每页最大条数（§6.1）。
	MaxPageSize = 100

	principalCtxKey = "authPrincipal"
)

// Principal 为鉴权主体的中性类型别名（对应 §4.2）。
type Principal = protocol.Principal

// RespondError 输出统一 JSON 错误格式并附带 requestId（对应 §6.1）。
func RespondError(c *gin.Context, err error) {
	status, code, msg, retryAfter := protocol.MapErrorToHTTP(err)
	if retryAfter > 0 {
		c.Header("Retry-After", strconv.Itoa(retryAfter))
	}
	c.JSON(status, protocol.ErrorResponse{
		Code:      code,
		Message:   msg,
		RequestID: logging.RequestIDFromContext(c.Request.Context()),
	})
}

// SetPrincipal 将已鉴权主体写入 Gin 请求上下文。
func SetPrincipal(c *gin.Context, p *Principal) {
	c.Set(principalCtxKey, p)
}

// PrincipalFromGin 从 Gin 请求上下文读取当前登录主体。
func PrincipalFromGin(c *gin.Context) (*Principal, bool) {
	v, exists := c.Get(principalCtxKey)
	if !exists {
		return nil, false
	}
	p, ok := v.(*Principal)
	return p, ok
}

// ParsePage 从 HTTP 查询参数解析并归一化 page 与 size（page<=0 回落为 1、>MaxPage 钳制为 MaxPage；size<=0 或 >100 回落为 20，对应 §6.1、ISSUE-029）。
func ParsePage(c *gin.Context) (page, size int) {
	page, err := strconv.Atoi(c.DefaultQuery("page", strconv.Itoa(DefaultPage)))
	if err != nil || page <= 0 {
		page = DefaultPage
	} else if page > MaxPage {
		page = MaxPage
	}
	size, err = strconv.Atoi(c.DefaultQuery("size", strconv.Itoa(DefaultPageSize)))
	if err != nil || size <= 0 || size > MaxPageSize {
		size = DefaultPageSize
	}
	return page, size
}

// PathUint64 从 Gin 路径参数中解析 uint64 标识符；非法时返回 422 VALIDATION_ERROR。
func PathUint64(c *gin.Context, name string) (uint64, error) {
	id, err := strconv.ParseUint(c.Param(name), 10, 64)
	if err != nil {
		return 0, protocol.NewAppError(http.StatusUnprocessableEntity, "VALIDATION_ERROR", fmt.Sprintf("invalid %s", name), err)
	}
	return id, nil
}
