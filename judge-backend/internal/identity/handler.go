package identity

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/logging"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

const (
	SessionCookieName = "oj_session"
	CSRFHeaderName    = "X-CSRF-Token"
	principalCtxKey   = "authPrincipal"
)

// AuthHandler 处理登录、登出与当前用户信息（对应 §4.7、§6.1）。
type AuthHandler struct {
	svc          *IdentityService
	cookieSecure bool
}

// NewAuthHandler 创建认证边界处理器。
func NewAuthHandler(svc *IdentityService, cookieSecure bool) *AuthHandler {
	return &AuthHandler{svc: svc, cookieSecure: cookieSecure}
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

// Login 处理 POST /api/v1/auth/login。
func (h *AuthHandler) Login(c *gin.Context) {
	var req loginRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		RespondError(c, protocol.NewAppError(http.StatusUnprocessableEntity, "VALIDATION_ERROR", "invalid login payload", err))
		return
	}
	res, err := h.svc.Login(c.Request.Context(), req.Username, req.Password)
	if err != nil {
		RespondError(c, err)
		return
	}
	c.SetSameSite(http.SameSiteLaxMode)
	c.SetCookie(SessionCookieName, res.RawToken, int(h.svc.sessionTTL.Seconds()), "/", "", h.cookieSecure, true)
	c.JSON(http.StatusOK, gin.H{
		"user": userSummaryDTO{
			ID:          strconv.FormatUint(res.User.ID, 10),
			Username:    res.User.Username,
			DisplayName: res.User.DisplayName,
			Role:        res.User.Role,
			Status:      res.User.Status,
		},
		"csrfToken": res.CSRFToken,
	})
}

// Logout 处理 POST /api/v1/auth/logout。
func (h *AuthHandler) Logout(c *gin.Context) {
	if raw, err := c.Cookie(SessionCookieName); err == nil && raw != "" {
		_ = h.svc.Logout(c.Request.Context(), raw)
	}
	c.SetCookie(SessionCookieName, "", -1, "/", "", h.cookieSecure, true)
	c.Status(http.StatusNoContent)
}

// Me 处理 GET /api/v1/me。
func (h *AuthHandler) Me(c *gin.Context) {
	p, ok := PrincipalFromGin(c)
	if !ok {
		RespondError(c, protocol.ErrUnauthorized)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"id":          strconv.FormatUint(p.UserID, 10),
		"username":    p.Username,
		"displayName": p.DisplayName,
		"role":        p.Role,
		"csrfToken":   h.svc.DeriveCSRFToken(p.TokenHash),
	})
}

// AuthMiddleware 验证服务端 Cookie 会话并注入 AuthPrincipal（对应 §4.2、§6.1）。
func (h *AuthHandler) AuthMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		raw, err := c.Cookie(SessionCookieName)
		if err != nil || raw == "" {
			RespondError(c, protocol.ErrUnauthorized)
			c.Abort()
			return
		}
		p, err := h.svc.Authenticate(c.Request.Context(), raw)
		if err != nil {
			RespondError(c, protocol.ErrUnauthorized)
			c.Abort()
			return
		}
		c.Set(principalCtxKey, p)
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
		p, ok := PrincipalFromGin(c)
		if !ok {
			RespondError(c, protocol.ErrUnauthorized)
			c.Abort()
			return
		}
		if !h.svc.VerifyCSRFToken(p.TokenHash, c.GetHeader(CSRFHeaderName)) {
			RespondError(c, protocol.NewAppError(http.StatusForbidden, "CSRF_INVALID", "invalid csrf token", nil))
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
		p, ok := PrincipalFromGin(c)
		if !ok {
			RespondError(c, protocol.ErrUnauthorized)
			c.Abort()
			return
		}
		if _, exists := allowed[p.Role]; !exists {
			RespondError(c, protocol.ErrForbidden)
			c.Abort()
			return
		}
		c.Next()
	}
}

// PrincipalFromGin 从 Gin 上下文读取当前登录主体。
func PrincipalFromGin(c *gin.Context) (*AuthPrincipal, bool) {
	v, exists := c.Get(principalCtxKey)
	if !exists {
		return nil, false
	}
	p, ok := v.(*AuthPrincipal)
	return p, ok
}

// AdminUserHandler 处理管理员用户管理接口（对应 UC-10、§6.1）。
type AdminUserHandler struct {
	svc *IdentityService
}

// NewAdminUserHandler 创建管理员用户管理处理器。
func NewAdminUserHandler(svc *IdentityService) *AdminUserHandler {
	return &AdminUserHandler{svc: svc}
}

type createUserRequest struct {
	Username        string            `json:"username" binding:"required"`
	DisplayName     string            `json:"displayName" binding:"required"`
	InitialPassword string            `json:"initialPassword" binding:"required"`
	Role            protocol.UserRole `json:"role" binding:"required"`
}

// CreateUser 处理 POST /api/v1/admin/users。
func (h *AdminUserHandler) CreateUser(c *gin.Context) {
	actor, _ := PrincipalFromGin(c)
	var req createUserRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		RespondError(c, protocol.NewAppError(http.StatusUnprocessableEntity, "VALIDATION_ERROR", "invalid request body", err))
		return
	}
	u, err := h.svc.CreateUser(c.Request.Context(), actor, req.Username, req.DisplayName, req.InitialPassword, req.Role)
	if err != nil {
		RespondError(c, err)
		return
	}
	c.JSON(http.StatusCreated, userSummaryDTO{
		ID:          strconv.FormatUint(u.ID, 10),
		Username:    u.Username,
		DisplayName: u.DisplayName,
		Role:        u.Role,
		Status:      u.Status,
	})
}

type updateUserStatusRequest struct {
	Status protocol.UserStatus `json:"status" binding:"required"`
}

// UpdateUserStatus 处理 PATCH /api/v1/admin/users/{id}/status。
func (h *AdminUserHandler) UpdateUserStatus(c *gin.Context) {
	actor, _ := PrincipalFromGin(c)
	targetID, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		RespondError(c, protocol.NewAppError(http.StatusUnprocessableEntity, "VALIDATION_ERROR", "invalid user id", err))
		return
	}
	var req updateUserStatusRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		RespondError(c, protocol.NewAppError(http.StatusUnprocessableEntity, "VALIDATION_ERROR", "invalid status payload", err))
		return
	}
	if err := h.svc.UpdateUserStatus(c.Request.Context(), actor, targetID, req.Status); err != nil {
		RespondError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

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
