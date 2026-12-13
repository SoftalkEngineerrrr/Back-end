package judge

import (
	"crypto/subtle"
	"io"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/SoftalkEngineerrrr/Back-end/internal/httpx"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// InternalJudgeHandler 处理 /internal/v1/attempts/... 内部评测接口（对应 §4.7、§6.2）。
type InternalJudgeHandler struct {
	coord        *JudgeCoordinator
	serviceToken string
}

// NewInternalJudgeHandler 创建内部评测接口处理器。
func NewInternalJudgeHandler(coord *JudgeCoordinator, serviceToken string) *InternalJudgeHandler {
	return &InternalJudgeHandler{coord: coord, serviceToken: serviceToken}
}

// WorkerAuthMiddleware 校验 Worker 服务凭据（禁止复用用户 Cookie 会话，对应 §4.2、§6.2）。
func (h *InternalJudgeHandler) WorkerAuthMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		const prefix = "Bearer "
		authz := c.GetHeader("Authorization")
		if len(authz) <= len(prefix) || authz[:len(prefix)] != prefix {
			httpx.RespondError(c, protocol.ErrUnauthorized)
			c.Abort()
			return
		}
		token := authz[len(prefix):]
		if subtle.ConstantTimeCompare([]byte(token), []byte(h.serviceToken)) != 1 {
			httpx.RespondError(c, protocol.ErrUnauthorized)
			c.Abort()
			return
		}
		c.Next()
	}
}

// Claim 处理 POST /internal/v1/attempts/{id}/claim。
func (h *InternalJudgeHandler) Claim(c *gin.Context) {
	attemptID, err := httpx.PathUint64(c, "id")
	if err != nil {
		httpx.RespondError(c, err)
		return
	}
	var req protocol.ClaimRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.RespondError(c, protocol.ErrValidation)
		return
	}
	res, err := h.coord.Claim(c.Request.Context(), attemptID, req.WorkerID)
	if err != nil {
		httpx.RespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, res)
}

// Heartbeat 处理 POST /internal/v1/attempts/{id}/heartbeat。
func (h *InternalJudgeHandler) Heartbeat(c *gin.Context) {
	attemptID, err := httpx.PathUint64(c, "id")
	if err != nil {
		httpx.RespondError(c, err)
		return
	}
	var req protocol.HeartbeatRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.RespondError(c, protocol.ErrValidation)
		return
	}
	res, err := h.coord.Heartbeat(c.Request.Context(), attemptID, req.LeaseToken)
	if err != nil {
		httpx.RespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, res)
}

// UpdatePhase 处理 POST /internal/v1/attempts/{id}/phase。
func (h *InternalJudgeHandler) UpdatePhase(c *gin.Context) {
	attemptID, err := httpx.PathUint64(c, "id")
	if err != nil {
		httpx.RespondError(c, err)
		return
	}
	var req protocol.PhaseUpdateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.RespondError(c, protocol.ErrValidation)
		return
	}
	if err := h.coord.UpdatePhase(c.Request.Context(), attemptID, req.LeaseToken, req.Phase); err != nil {
		httpx.RespondError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// DownloadArtifact 处理 GET /internal/v1/attempts/{id}/artifacts/{caseId}/{kind}。
func (h *InternalJudgeHandler) DownloadArtifact(c *gin.Context) {
	attemptID, err := httpx.PathUint64(c, "id")
	if err != nil {
		httpx.RespondError(c, err)
		return
	}
	caseID, err := httpx.PathUint64(c, "caseId")
	if err != nil {
		httpx.RespondError(c, err)
		return
	}
	kind := protocol.ArtifactKind(c.Param("kind"))
	if kind != protocol.ArtifactInput && kind != protocol.ArtifactExpected {
		httpx.RespondError(c, protocol.ErrValidation)
		return
	}
	leaseToken := c.GetHeader("X-Lease-Token")
	if leaseToken == "" {
		httpx.RespondError(c, protocol.ErrUnauthorized)
		return
	}
	rc, err := h.coord.OpenArtifact(c.Request.Context(), attemptID, caseID, kind, leaseToken)
	if err != nil {
		httpx.RespondError(c, err)
		return
	}
	defer rc.Close()

	c.Header("Content-Type", "application/octet-stream")
	c.Status(http.StatusOK)
	// HTTP 响应头已发送，流写入中断由客户端重试下载，无法改写 HTTP 状态码。
	_, _ = io.Copy(c.Writer, rc)
}

// ReportResult 处理 POST /internal/v1/attempts/{id}/result（限制请求体 <= 256 KiB，对应 §6.2）。
func (h *InternalJudgeHandler) ReportResult(c *gin.Context) {
	attemptID, err := httpx.PathUint64(c, "id")
	if err != nil {
		httpx.RespondError(c, err)
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 256*1024)
	var req protocol.ResultReportRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.RespondError(c, protocol.ErrValidation)
		return
	}
	res, err := h.coord.Complete(c.Request.Context(), attemptID, req)
	if err != nil {
		httpx.RespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, res)
}

// ReportInfraFailure 处理 POST /internal/v1/attempts/{id}/infra-failure。
func (h *InternalJudgeHandler) ReportInfraFailure(c *gin.Context) {
	attemptID, err := httpx.PathUint64(c, "id")
	if err != nil {
		httpx.RespondError(c, err)
		return
	}
	var req protocol.InfraFailureRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.RespondError(c, protocol.ErrValidation)
		return
	}
	if err := h.coord.ReportInfraFailure(c.Request.Context(), attemptID, req); err != nil {
		httpx.RespondError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// AdminJudgeHandler 处理管理员任务运维与故障恢复接口（对应 UC-11、§4.7、§6.1）。
type AdminJudgeHandler struct {
	recovery *RecoveryService
}

// NewAdminJudgeHandler 创建管理员评测运维处理器。
func NewAdminJudgeHandler(recovery *RecoveryService) *AdminJudgeHandler {
	return &AdminJudgeHandler{recovery: recovery}
}

// ListTasks 处理 GET /api/v1/admin/judge/tasks。
func (h *AdminJudgeHandler) ListTasks(c *gin.Context) {
	page, size := httpx.ParsePage(c)
	var status *protocol.SubmissionStatus
	if raw := c.Query("status"); raw != "" {
		st := protocol.SubmissionStatus(raw)
		status = &st
	}
	items, total, err := h.recovery.AdminListTasks(c.Request.Context(), TaskFilter{
		Status: status,
		Page:   page,
		Size:   size,
	})
	if err != nil {
		httpx.RespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "total": total, "page": page, "size": size})
}

type recoverRequest struct {
	Reason string `json:"reason" binding:"required"`
}

// RecoverSubmission 处理 POST /api/v1/admin/submissions/{id}/recover（强制校验 Idempotency-Key，ISSUE-008）。
func (h *AdminJudgeHandler) RecoverSubmission(c *gin.Context) {
	admin, _ := httpx.PrincipalFromGin(c)
	subID, err := httpx.PathUint64(c, "id")
	if err != nil {
		httpx.RespondError(c, err)
		return
	}
	idempotencyKey := c.GetHeader("Idempotency-Key")
	if idempotencyKey == "" {
		httpx.RespondError(c, protocol.NewAppError(http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Idempotency-Key header is required", nil))
		return
	}
	var req recoverRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.RespondError(c, protocol.ErrValidation)
		return
	}
	newAttemptID, attemptNo, status, alreadyRecovered, err := h.recovery.AdminRecoverSubmission(c.Request.Context(), admin, subID, idempotencyKey, req.Reason)
	if err != nil {
		httpx.RespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"submissionId":     strconv.FormatUint(subID, 10),
		"newAttemptId":     strconv.FormatUint(newAttemptID, 10),
		"attemptNo":        attemptNo,
		"status":           status,
		"alreadyRecovered": alreadyRecovered,
	})
}
