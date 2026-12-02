package submission

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/SoftalkEngineerrrr/Back-end/internal/identity"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// SubmissionHandler 处理代码提交 HTTP 边界请求（对应 R01、S01、D02、§6.1）。
type SubmissionHandler struct {
	svc *SubmissionService
}

// NewSubmissionHandler 创建提交处理器。
func NewSubmissionHandler(svc *SubmissionService) *SubmissionHandler {
	return &SubmissionHandler{svc: svc}
}

type submitRequest struct {
	ProblemID  string            `json:"problemId" binding:"required"`
	ExamID     *string           `json:"examId"`
	Language   protocol.Language `json:"language" binding:"required"`
	SourceCode string            `json:"sourceCode" binding:"required"`
}

// Submit 处理 POST /api/v1/submissions，校验 Idempotency-Key 后交由 SubmissionService 持久化并返回 202。
func (h *SubmissionHandler) Submit(c *gin.Context) {
	p, _ := identity.PrincipalFromGin(c)
	idempotencyKey := c.GetHeader("Idempotency-Key")
	if idempotencyKey == "" {
		identity.RespondError(c, protocol.NewAppError(http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Idempotency-Key header is required", nil))
		return
	}
	var req submitRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		identity.RespondError(c, protocol.NewAppError(http.StatusUnprocessableEntity, "VALIDATION_ERROR", "invalid submission payload", err))
		return
	}
	problemID, err := strconv.ParseUint(req.ProblemID, 10, 64)
	if err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	var examID *uint64
	if req.ExamID != nil && *req.ExamID != "" {
		eid, err := strconv.ParseUint(*req.ExamID, 10, 64)
		if err != nil {
			identity.RespondError(c, protocol.ErrValidation)
			return
		}
		examID = &eid
	}

	res, err := h.svc.Submit(c.Request.Context(), p.UserID, SubmitCommand{
		ProblemID:  problemID,
		ExamID:     examID,
		Language:   req.Language,
		SourceCode: req.SourceCode,
	}, idempotencyKey)
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	c.JSON(http.StatusAccepted, res)
}

// QueryHandler 处理提交历史与详情查询（对应 R04、S04、§6.1）。
type QueryHandler struct {
	svc *AuthorizedQueryService
}

// NewQueryHandler 创建提交查询处理器。
func NewQueryHandler(svc *AuthorizedQueryService) *QueryHandler {
	return &QueryHandler{svc: svc}
}

// List 处理 GET /api/v1/submissions。
func (h *QueryHandler) List(c *gin.Context) {
	p, _ := identity.PrincipalFromGin(c)
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	size, _ := strconv.Atoi(c.DefaultQuery("size", "20"))
	if page <= 0 {
		page = 1
	}
	if size <= 0 || size > 100 {
		size = 20
	}

	var examID, problemID *uint64
	if raw := strings.TrimSpace(c.Query("examId")); raw != "" {
		if id, err := strconv.ParseUint(raw, 10, 64); err == nil {
			examID = &id
		}
	}
	if raw := strings.TrimSpace(c.Query("problemId")); raw != "" {
		if id, err := strconv.ParseUint(raw, 10, 64); err == nil {
			problemID = &id
		}
	}
	var ctxType *protocol.ContextType
	if raw := strings.TrimSpace(c.Query("context")); raw != "" {
		ct := protocol.ContextType(raw)
		ctxType = &ct
	}
	var status *protocol.SubmissionStatus
	if raw := strings.TrimSpace(c.Query("status")); raw != "" {
		st := protocol.SubmissionStatus(raw)
		status = &st
	}
	var verdict *protocol.Verdict
	if raw := strings.TrimSpace(c.Query("verdict")); raw != "" {
		vd := protocol.Verdict(raw)
		verdict = &vd
	}

	items, total, err := h.svc.ListSubmissions(c.Request.Context(), p, ListFilter{
		ContextType: ctxType,
		Status:      status,
		Verdict:     verdict,
		ExamID:      examID,
		ProblemID:   problemID,
		Page:        page,
		Size:        size,
	})
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "total": total, "page": page, "size": size})
}

// Get 处理 GET /api/v1/submissions/{id}。
func (h *QueryHandler) Get(c *gin.Context) {
	p, _ := identity.PrincipalFromGin(c)
	subID, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	view, err := h.svc.QuerySubmission(c.Request.Context(), p, subID)
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, view)
}
