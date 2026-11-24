package problem

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/SoftalkEngineerrrr/Back-end/internal/identity"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// ProblemHandler 处理题库查询与教师题目版本管理 HTTP 接口（对应 §4.7、§6.1）。
type ProblemHandler struct {
	svc        *ProblemService
	validation *ReferenceValidationService
}

// NewProblemHandler 创建题目模块边界处理器。
func NewProblemHandler(svc *ProblemService, validation *ReferenceValidationService) *ProblemHandler {
	return &ProblemHandler{svc: svc, validation: validation}
}

// ListPublic 处理 GET /api/v1/problems。
func (h *ProblemHandler) ListPublic(c *gin.Context) {
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	size, _ := strconv.Atoi(c.DefaultQuery("size", "20"))
	var diff *protocol.Difficulty
	if raw := c.Query("difficulty"); raw != "" {
		d := protocol.Difficulty(raw)
		diff = &d
	}
	items, total, err := h.svc.ListPublic(c.Request.Context(), ProblemFilter{
		Keyword:    c.Query("keyword"),
		Difficulty: diff,
		Page:       page,
		Size:       size,
	})
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	out := make([]gin.H, 0, len(items))
	for _, p := range items {
		out = append(out, gin.H{
			"id":         strconv.FormatUint(p.ID, 10),
			"title":      p.Title,
			"visibility": p.Visibility,
			"status":     p.Status,
		})
	}
	c.JSON(http.StatusOK, gin.H{"items": out, "total": total, "page": page, "size": size})
}

// GetPublic 处理 GET /api/v1/problems/{id}。
func (h *ProblemHandler) GetPublic(c *gin.Context) {
	p, _ := identity.PrincipalFromGin(c)
	problemID, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		identity.RespondError(c, protocol.NewAppError(http.StatusUnprocessableEntity, "VALIDATION_ERROR", "invalid problem id", err))
		return
	}
	detail, err := h.svc.GetPublic(c.Request.Context(), p, problemID)
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, detail)
}

type createProblemRequest struct {
	Title       string              `json:"title" binding:"required,max=200"`
	StatementMD string              `json:"statementMd" binding:"required"`
	Difficulty  protocol.Difficulty `json:"difficulty" binding:"required"`
}

// Create 处理 POST /api/v1/teacher/problems。
func (h *ProblemHandler) Create(c *gin.Context) {
	teacher, _ := identity.PrincipalFromGin(c)
	var req createProblemRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		identity.RespondError(c, protocol.NewAppError(http.StatusUnprocessableEntity, "VALIDATION_ERROR", "invalid create problem payload", err))
		return
	}
	p, v, err := h.svc.CreateProblem(c.Request.Context(), teacher, req.Title, req.StatementMD, req.Difficulty)
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{
		"problemId": strconv.FormatUint(p.ID, 10),
		"versionId": strconv.FormatUint(v.ID, 10),
		"versionNo": v.VersionNo,
		"status":    v.Status,
	})
}

type forkVersionRequest struct {
	SourceVersionID string `json:"sourceVersionId" binding:"required"`
}

// ForkVersion 处理 POST /api/v1/teacher/problems/{id}/versions。
func (h *ProblemHandler) ForkVersion(c *gin.Context) {
	teacher, _ := identity.PrincipalFromGin(c)
	problemID, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	var req forkVersionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	srcID, err := strconv.ParseUint(req.SourceVersionID, 10, 64)
	if err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	v, err := h.svc.ForkVersion(c.Request.Context(), teacher, problemID, srcID)
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{
		"versionId": strconv.FormatUint(v.ID, 10),
		"versionNo": v.VersionNo,
		"status":    v.Status,
	})
}

type updateVersionRequest struct {
	Revision         uint32               `json:"revision"`
	StatementMD      string               `json:"statementMd" binding:"required"`
	Difficulty       protocol.Difficulty  `json:"difficulty" binding:"required"`
	CheckerType      protocol.CheckerType `json:"checkerType" binding:"required"`
	TimeLimitMS      uint32               `json:"timeLimitMs" binding:"required"`
	WallLimitMS      uint32               `json:"wallLimitMs" binding:"required"`
	MemoryLimitKB    uint32               `json:"memoryLimitKb" binding:"required"`
	OutputLimitBytes uint32               `json:"outputLimitBytes" binding:"required"`
}

// UpdateVersion 处理 PUT /api/v1/teacher/problem-versions/{id}。
func (h *ProblemHandler) UpdateVersion(c *gin.Context) {
	teacher, _ := identity.PrincipalFromGin(c)
	versionID, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	var req updateVersionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	err = h.svc.UpdateDraftVersion(c.Request.Context(), teacher, versionID, UpdateDraftInput{
		Revision:         req.Revision,
		StatementMD:      req.StatementMD,
		Difficulty:       req.Difficulty,
		CheckerType:      req.CheckerType,
		TimeLimitMS:      req.TimeLimitMS,
		WallLimitMS:      req.WallLimitMS,
		MemoryLimitKB:    req.MemoryLimitKB,
		OutputLimitBytes: req.OutputLimitBytes,
	})
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// UploadCase 处理 POST /api/v1/teacher/problem-versions/{id}/cases。
func (h *ProblemHandler) UploadCase(c *gin.Context) {
	teacher, _ := identity.PrincipalFromGin(c)
	versionID, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	ordinal64, err := strconv.ParseUint(c.PostForm("ordinal"), 10, 16)
	if err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	isSample := c.PostForm("isSample") == "true"

	inFile, err := c.FormFile("input")
	if err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	expFile, err := c.FormFile("expected")
	if err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	inReader, err := inFile.Open()
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	defer inReader.Close()
	expReader, err := expFile.Open()
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	defer expReader.Close()

	tc, err := h.svc.UploadTestCase(c.Request.Context(), teacher, versionID, uint16(ordinal64), isSample, inReader, expReader)
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{
		"testCaseId":   strconv.FormatUint(tc.ID, 10),
		"ordinal":      tc.Ordinal,
		"isSample":     tc.IsSample,
		"inputHash":    tc.InputHash,
		"expectedHash": tc.ExpectedHash,
	})
}

type validateVersionRequest struct {
	Language   protocol.Language `json:"language" binding:"required"`
	SourceCode string            `json:"sourceCode" binding:"required"`
}

// ValidateVersion 处理 POST /api/v1/teacher/problem-versions/{id}/validate（返回 202 与 VALIDATION 提交编号）。
func (h *ProblemHandler) ValidateVersion(c *gin.Context) {
	teacher, _ := identity.PrincipalFromGin(c)
	versionID, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	var req validateVersionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	subID, err := h.validation.ValidateVersion(c.Request.Context(), teacher, versionID, req.Language, req.SourceCode)
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	c.JSON(http.StatusAccepted, gin.H{
		"validationSubmissionId": strconv.FormatUint(subID, 10),
		"status":                 protocol.VersionValidating,
	})
}

type publishProblemRequest struct {
	VersionID  string                     `json:"versionId" binding:"required"`
	Visibility protocol.ProblemVisibility `json:"visibility" binding:"required"`
}

// Publish 处理 POST /api/v1/teacher/problems/{id}/publish。
func (h *ProblemHandler) Publish(c *gin.Context) {
	teacher, _ := identity.PrincipalFromGin(c)
	problemID, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	var req publishProblemRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	versionID, err := strconv.ParseUint(req.VersionID, 10, 64)
	if err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	if err := h.svc.PublishProblem(c.Request.Context(), teacher, problemID, versionID, req.Visibility); err != nil {
		identity.RespondError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}
