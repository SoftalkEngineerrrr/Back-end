package identity

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/SoftalkEngineerrrr/Back-end/internal/httpx"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/logging"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

const (
	SessionCookieName = "oj_session"
	CSRFCookieName    = "csrf_token"
	CSRFHeaderName    = "X-CSRF-Token"

	loginRateLimitWindow      = 5 * time.Minute
	loginRateLimitMaxFailures = 10
)

// loginRateLimiter 基于内存滑动窗口按 IP 与账号双维度限制连续登录失败（ISSUE-017）。
type loginRateLimiter struct {
	mu       sync.Mutex
	failures map[string][]time.Time
}

func newLoginRateLimiter() *loginRateLimiter {
	return &loginRateLimiter{failures: make(map[string][]time.Time)}
}

func (l *loginRateLimiter) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	cutoff := now.Add(-loginRateLimitWindow)
	ts := l.failures[key]
	kept := ts[:0]
	for _, t := range ts {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		delete(l.failures, key)
		return true
	}
	l.failures[key] = kept
	return len(kept) < loginRateLimitMaxFailures
}

func (l *loginRateLimiter) recordFailure(key string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	cutoff := now.Add(-loginRateLimitWindow)
	ts := l.failures[key]
	kept := ts[:0]
	for _, t := range ts {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	l.failures[key] = append(kept, now)
}

func (l *loginRateLimiter) reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.failures, key)
}

// AuthHandler 处理登录、登出与当前用户信息（对应 §4.7、§6.1）。
type AuthHandler struct {
	svc          *IdentityService
	cookieSecure bool
	limiter      *loginRateLimiter
}

// NewAuthHandler 创建认证边界处理器。
func NewAuthHandler(svc *IdentityService, cookieSecure bool) *AuthHandler {
	return &AuthHandler{
		svc:          svc,
		cookieSecure: cookieSecure,
		limiter:      newLoginRateLimiter(),
	}
}

type loginRequest struct {
	Username string `json:"username" binding:"required"`
	Password string `json:"password" binding:"required"`
}

type userSummaryDTO struct {
	ID          string              `json:"id"`
	Username    string              `json:"username"`
	DisplayName string              `json:"displayName"`
	Role        protocol.UserRole   `json:"role"`
	Status      protocol.UserStatus `json:"status"`
}

func toUserSummaryDTO(u *User) userSummaryDTO {
	return userSummaryDTO{
		ID:          strconv.FormatUint(u.ID, 10),
		Username:    u.Username,
		DisplayName: u.DisplayName,
		Role:        u.Role,
		Status:      u.Status,
	}
}

// Login 处理 POST /api/v1/auth/login（含 IP+账号双维度防爆破限流，ISSUE-017）。
func (h *AuthHandler) Login(c *gin.Context) {
	var req loginRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.RespondError(c, protocol.NewAppError(http.StatusUnprocessableEntity, "VALIDATION_ERROR", "invalid login payload", err))
		return
	}
	now := time.Now().UTC()
	ipKey := "ip:" + c.ClientIP()
	userKey := "user:" + NormalizeUsername(req.Username)
	if h.limiter != nil && (!h.limiter.allow(ipKey, now) || !h.limiter.allow(userKey, now)) {
		err429 := protocol.NewAppError(http.StatusTooManyRequests, "RATE_LIMITED", "too many failed login attempts, please retry later", nil)
		err429.RetryAfter = 60
		httpx.RespondError(c, err429)
		return
	}
	res, err := h.svc.Login(c.Request.Context(), req.Username, req.Password)
	if err != nil {
		if h.limiter != nil && errors.Is(err, protocol.ErrUnauthorized) {
			h.limiter.recordFailure(ipKey, now)
			h.limiter.recordFailure(userKey, now)
		}
		httpx.RespondError(c, err)
		return
	}
	if h.limiter != nil {
		h.limiter.reset(userKey)
	}
	maxAge := int(h.svc.sessionTTL.Seconds())
	c.SetSameSite(http.SameSiteLaxMode)
	c.SetCookie(SessionCookieName, res.RawToken, maxAge, "/", "", h.cookieSecure, true)
	c.SetCookie(CSRFCookieName, res.CSRFToken, maxAge, "/", "", h.cookieSecure, false)
	c.JSON(http.StatusOK, gin.H{
		"user":       toUserSummaryDTO(res.User),
		"serverTime": res.ServerTime.UTC().Format(time.RFC3339Nano),
		"csrfToken":  res.CSRFToken,
	})
}

// Logout 处理 POST /api/v1/auth/logout。
func (h *AuthHandler) Logout(c *gin.Context) {
	if raw, err := c.Cookie(SessionCookieName); err == nil && raw != "" {
		if err := h.svc.Logout(c.Request.Context(), raw); err != nil {
			// 会话撤销失败记录日志但仍清理浏览器 Cookie，避免用户被困在登录态。
			slog.Warn("revoke session during logout failed", "requestId", logging.RequestIDFromContext(c.Request.Context()), "error", err)
		}
	}
	c.SetSameSite(http.SameSiteLaxMode)
	c.SetCookie(SessionCookieName, "", -1, "/", "", h.cookieSecure, true)
	c.SetCookie(CSRFCookieName, "", -1, "/", "", h.cookieSecure, false)
	c.Status(http.StatusNoContent)
}

// Me 处理 GET /api/v1/me，返回对齐前端 MeResponse 的 { user, serverTime, csrfToken }。
func (h *AuthHandler) Me(c *gin.Context) {
	p, ok := httpx.PrincipalFromGin(c)
	if !ok {
		httpx.RespondError(c, protocol.ErrUnauthorized)
		return
	}
	serverNow, err := h.svc.ServerNow(c.Request.Context())
	if err != nil {
		serverNow = time.Now().UTC()
	}
	csrfToken := h.svc.DeriveCSRFToken(p.TokenHash)
	c.SetSameSite(http.SameSiteLaxMode)
	c.SetCookie(CSRFCookieName, csrfToken, int(h.svc.sessionTTL.Seconds()), "/", "", h.cookieSecure, false)
	c.JSON(http.StatusOK, gin.H{
		"user": userSummaryDTO{
			ID:          strconv.FormatUint(p.UserID, 10),
			Username:    p.Username,
			DisplayName: p.DisplayName,
			Role:        p.Role,
			Status:      protocol.UserStatusActive,
		},
		"serverTime": serverNow.UTC().Format(time.RFC3339Nano),
		"csrfToken":  csrfToken,
	})
}

// AuthMiddleware 验证服务端 Cookie 会话并注入 Principal（对应 §4.2、§6.1）。
func (h *AuthHandler) AuthMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		raw, err := c.Cookie(SessionCookieName)
		if err != nil || raw == "" {
			httpx.RespondError(c, protocol.ErrUnauthorized)
			c.Abort()
			return
		}
		p, err := h.svc.Authenticate(c.Request.Context(), raw)
		if err != nil {
			if errors.Is(err, protocol.ErrUnauthorized) {
				httpx.RespondError(c, protocol.ErrUnauthorized)
			} else {
				slog.Error("authenticate failed due to backend error", "requestId", logging.RequestIDFromContext(c.Request.Context()), "error", err)
				httpx.RespondError(c, err)
			}
			c.Abort()
			return
		}
		httpx.SetPrincipal(c, p)
		c.Next()
	}
}

// CSRFMiddleware 对写请求校验 X-CSRF-Token（对应 §5.3.2、§6.1）。
func (h *AuthHandler) CSRFMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		switch c.Request.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			c.Next()
			return
		}
		p, ok := httpx.PrincipalFromGin(c)
		if !ok {
			httpx.RespondError(c, protocol.ErrUnauthorized)
			c.Abort()
			return
		}
		if !h.svc.VerifyCSRFToken(p.TokenHash, c.GetHeader(CSRFHeaderName)) {
			httpx.RespondError(c, protocol.NewAppError(http.StatusForbidden, "CSRF_INVALID", "invalid csrf token", nil))
			c.Abort()
			return
		}
		c.Next()
	}
}

// RequireRoles 校验主体角色是否在允许列表中（对应 §3.1、§6.1）。
func RequireRoles(roles ...protocol.UserRole) gin.HandlerFunc {
	allowed := make(map[protocol.UserRole]struct{}, len(roles))
	for _, r := range roles {
		allowed[r] = struct{}{}
	}
	return func(c *gin.Context) {
		p, ok := httpx.PrincipalFromGin(c)
		if !ok {
			httpx.RespondError(c, protocol.ErrUnauthorized)
			c.Abort()
			return
		}
		if _, exists := allowed[p.Role]; !exists {
			httpx.RespondError(c, protocol.ErrForbidden)
			c.Abort()
			return
		}
		c.Next()
	}
}

// AuditListFunc 提供管理员只读分页查询审计日志的窄回调。
type AuditListFunc func(ctx context.Context, page, size int) ([]logging.AuditLogView, int64, error)

// AdminUserHandler 处理管理员用户管理、审计日志查询与教师学生名单查询接口（对应 UC-10、§6.1）。
type AdminUserHandler struct {
	svc       *IdentityService
	listAudit AuditListFunc
}

// NewAdminUserHandler 创建管理员用户管理处理器。
func NewAdminUserHandler(svc *IdentityService, listAudit AuditListFunc) *AdminUserHandler {
	return &AdminUserHandler{svc: svc, listAudit: listAudit}
}

// ListUsers 处理 GET /api/v1/admin/users。
func (h *AdminUserHandler) ListUsers(c *gin.Context) {
	page, size := httpx.ParsePage(c)
	users, total, err := h.svc.ListUsers(c.Request.Context(), page, size)
	if err != nil {
		httpx.RespondError(c, err)
		return
	}
	items := make([]userSummaryDTO, 0, len(users))
	for i := range users {
		items = append(items, toUserSummaryDTO(&users[i]))
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "total": total, "page": page, "size": size})
}

// ListStudents 处理 GET /api/v1/teacher/students，供教师在考试配置页勾选名单。
func (h *AdminUserHandler) ListStudents(c *gin.Context) {
	users, err := h.svc.ListActiveStudents(c.Request.Context())
	if err != nil {
		httpx.RespondError(c, err)
		return
	}
	items := make([]userSummaryDTO, 0, len(users))
	for i := range users {
		items = append(items, toUserSummaryDTO(&users[i]))
	}
	c.JSON(http.StatusOK, items)
}

// ListAudit 处理 GET /api/v1/admin/audit。
func (h *AdminUserHandler) ListAudit(c *gin.Context) {
	page, size := httpx.ParsePage(c)
	if h.listAudit == nil {
		c.JSON(http.StatusOK, gin.H{"items": []logging.AuditLogView{}, "total": 0, "page": page, "size": size})
		return
	}
	items, total, err := h.listAudit(c.Request.Context(), page, size)
	if err != nil {
		httpx.RespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "total": total, "page": page, "size": size})
}

type createUserRequest struct {
	Username        string            `json:"username" binding:"required"`
	DisplayName     string            `json:"displayName" binding:"required"`
	InitialPassword string            `json:"initialPassword" binding:"required"`
	Role            protocol.UserRole `json:"role" binding:"required"`
}

// CreateUser 处理 POST /api/v1/admin/users。
func (h *AdminUserHandler) CreateUser(c *gin.Context) {
	actor, _ := httpx.PrincipalFromGin(c)
	var req createUserRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.RespondError(c, protocol.NewAppError(http.StatusUnprocessableEntity, "VALIDATION_ERROR", "invalid request body", err))
		return
	}
	u, err := h.svc.CreateUser(c.Request.Context(), actor, req.Username, req.DisplayName, req.InitialPassword, req.Role)
	if err != nil {
		httpx.RespondError(c, err)
		return
	}
	c.JSON(http.StatusCreated, toUserSummaryDTO(u))
}

type updateUserStatusRequest struct {
	Status protocol.UserStatus `json:"status" binding:"required"`
}

// UpdateUserStatus 处理 PATCH /api/v1/admin/users/{id}/status。
func (h *AdminUserHandler) UpdateUserStatus(c *gin.Context) {
	actor, _ := httpx.PrincipalFromGin(c)
	targetID, err := httpx.PathUint64(c, "id")
	if err != nil {
		httpx.RespondError(c, err)
		return
	}
	var req updateUserStatusRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.RespondError(c, protocol.NewAppError(http.StatusUnprocessableEntity, "VALIDATION_ERROR", "invalid status payload", err))
		return
	}
	if err := h.svc.UpdateUserStatus(c.Request.Context(), actor, targetID, req.Status); err != nil {
		httpx.RespondError(c, err)
		return
	}
	updated, err := h.svc.GetUserByID(c.Request.Context(), targetID)
	if err != nil {
		httpx.RespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, toUserSummaryDTO(updated))
}
