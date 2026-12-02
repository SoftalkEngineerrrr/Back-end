package problem

import (
	"io"
	"net/http"
	"strconv"
	"strings"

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
	page, size = normalizePage(page, size)
	var diff *protocol.Difficulty
	if raw := strings.TrimSpace(c.Query("difficulty")); raw != "" {
		d := protocol.Difficulty(raw)
		diff = &d
	}
	items, total, err := h.svc.ListPublicSummaries(c.Request.Context(), ProblemFilter{
		Keyword:    c.Query("keyword"),
		Difficulty: diff,
		Page:       page,
		Size:       size,
	})
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "total": total, "page": page, "size": size})
}

// GetPublic 处理 GET /api/v1/problems/{id}。
func (h *ProblemHandler) GetPublic(c *gin.Context) {
	p, _ := identity.PrincipalFromGin(c)
	problemID, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		identity.RespondError(c, protocol.NewAppError(http.StatusUnprocessableEntity, "VALIDATION_ERROR", "invalid problem id", err))
		return
	}
	detail, err := h.svc.GetPublicDetail(c.Request.Context(), p, problemID)
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, detail)
}

// ListTeacherProblems 处理 GET /api/v1/teacher/problems。
func (h *ProblemHandler) ListTeacherProblems(c *gin.Context) {
	teacher, _ := identity.PrincipalFromGin(c)
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	size, _ := strconv.Atoi(c.DefaultQuery("size", "20"))
	page, size = normalizePage(page, size)
	items, total, err := h.svc.ListTeacherProblems(c.Request.Context(), teacher, ProblemFilter{
		Keyword: c.Query("keyword"),
		Page:    page,
		Size:    size,
	})
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "total": total, "page": page, "size": size})
}

// ListReadyVersions 处理 GET /api/v1/teacher/ready-versions。
func (h *ProblemHandler) ListReadyVersions(c *gin.Context) {
	teacher, _ := identity.PrincipalFromGin(c)
	items, err := h.svc.ListReadyVersions(c.Request.Context(), teacher)
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, items)
}

// GetVersion 处理 GET /api/v1/teacher/problem-versions/{id}。
func (h *ProblemHandler) GetVersion(c *gin.Context) {
	teacher, _ := identity.PrincipalFromGin(c)
	versionID, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	draft, err := h.svc.GetVersionDraft(c.Request.Context(), teacher, versionID)
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, draft)
}

type createProblemRequest struct {
	Title             string                     `json:"title" binding:"required,max=200"`
	Visibility        protocol.ProblemVisibility `json:"visibility"`
	StatementMarkdown string                     `json:"statementMarkdown"`
	StatementMD       string                     `json:"statementMd"`
	Difficulty        protocol.Difficulty        `json:"difficulty" binding:"required"`
}

// Create 处理 POST /api/v1/teacher/problems。
func (h *ProblemHandler) Create(c *gin.Context) {
	teacher, _ := identity.PrincipalFromGin(c)
	var req createProblemRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		identity.RespondError(c, protocol.NewAppError(http.StatusUnprocessableEntity, "VALIDATION_ERROR", "invalid create problem payload", err))
		return
	}
	stmt := req.StatementMarkdown
	if stmt == "" {
		stmt = req.StatementMD
	}
	if strings.TrimSpace(stmt) == "" {
		identity.RespondError(c, protocol.NewAppError(http.StatusUnprocessableEntity, "VALIDATION_ERROR", "statementMarkdown is required", nil))
		return
	}
	_, v, err := h.svc.CreateProblemWithVisibility(c.Request.Context(), teacher, req.Title, stmt, req.Difficulty, req.Visibility)
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	draft, err := h.svc.GetVersionDraft(c.Request.Context(), teacher, v.ID)
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	c.JSON(http.StatusCreated, draft)
}

type forkVersionRequest struct {
	SourceVersionID string `json:"sourceVersionId"`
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
	if err := c.ShouldBindJSON(&req); err != nil && err != io.EOF {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	var srcID uint64
	if strings.TrimSpace(req.SourceVersionID) != "" {
		srcID, err = strconv.ParseUint(req.SourceVersionID, 10, 64)
		if err != nil {
			identity.RespondError(c, protocol.ErrValidation)
			return
		}
	}
	v, err := h.svc.ForkVersion(c.Request.Context(), teacher, problemID, srcID)
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	draft, err := h.svc.GetVersionDraft(c.Request.Context(), teacher, v.ID)
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	c.JSON(http.StatusCreated, draft)
}

type updateVersionRequest struct {
	Revision          uint32                    `json:"revision"`
	StatementMarkdown string                    `json:"statementMarkdown"`
	StatementMD       string                    `json:"statementMd"`
	Difficulty        protocol.Difficulty       `json:"difficulty" binding:"required"`
	CheckerType       protocol.CheckerType      `json:"checkerType" binding:"required"`
	Limits            *protocol.ExecutionLimits `json:"limits"`
	TimeLimitMS       uint32                    `json:"timeLimitMs"`
	WallLimitMS       uint32                    `json:"wallLimitMs"`
	MemoryLimitKB     uint32                    `json:"memoryLimitKb"`
	OutputLimitBytes  uint32                    `json:"outputLimitBytes"`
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
	stmt := req.StatementMarkdown
	if stmt == "" {
		stmt = req.StatementMD
	}
	tl, wl, ml, ol := req.TimeLimitMS, req.WallLimitMS, req.MemoryLimitKB, req.OutputLimitBytes
	if req.Limits != nil {
		tl = req.Limits.TimeLimitMS
		wl = req.Limits.WallLimitMS
		ml = req.Limits.MemoryLimitKB
		ol = req.Limits.OutputLimitBytes
	}
	if strings.TrimSpace(stmt) == "" || tl == 0 || wl == 0 || ml == 0 || ol == 0 {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	err = h.svc.UpdateDraftVersion(c.Request.Context(), teacher, versionID, UpdateDraftInput{
		Revision:         req.Revision,
		StatementMD:      stmt,
		Difficulty:       req.Difficulty,
		CheckerType:      req.CheckerType,
		TimeLimitMS:      tl,
		WallLimitMS:      wl,
		MemoryLimitKB:    ml,
		OutputLimitBytes: ol,
	})
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	draft, err := h.svc.GetVersionDraft(c.Request.Context(), teacher, versionID)
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, draft)
}

type uploadCaseJSONRequest struct {
	Ordinal  uint16                `json:"ordinal" binding:"required"`
	IsSample bool                  `json:"isSample"`
	Kind     protocol.ArtifactKind `json:"kind" binding:"required"`
	Content  string                `json:"content"`
}

// UploadCase 处理 POST /api/v1/teacher/problem-versions/{id}/cases（兼容 JSON 单侧与 multipart 双文件）。
func (h *ProblemHandler) UploadCase(c *gin.Context) {
	teacher, _ := identity.PrincipalFromGin(c)
	versionID, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}

	contentType := c.GetHeader("Content-Type")
	if strings.HasPrefix(contentType, "application/json") {
		var req uploadCaseJSONRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			identity.RespondError(c, protocol.ErrValidation)
			return
		}
		if _, err := h.svc.UploadTestCaseSide(c.Request.Context(), teacher, versionID, req.Ordinal, req.IsSample, req.Kind, req.Content); err != nil {
			identity.RespondError(c, err)
			return
		}
		draft, err := h.svc.GetVersionDraft(c.Request.Context(), teacher, versionID)
		if err != nil {
			identity.RespondError(c, err)
			return
		}
		c.JSON(http.StatusCreated, draft)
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

	if _, err := h.svc.UploadTestCase(c.Request.Context(), teacher, versionID, uint16(ordinal64), isSample, inReader, expReader); err != nil {
		identity.RespondError(c, err)
		return
	}
	draft, err := h.svc.GetVersionDraft(c.Request.Context(), teacher, versionID)
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	c.JSON(http.StatusCreated, draft)
}

type validateVersionRequest struct {
	Language        protocol.Language `json:"language"`
	SourceCode      string            `json:"sourceCode"`
	ReferenceSource string            `json:"referenceSource"`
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
	src := req.ReferenceSource
	if src == "" {
		src = req.SourceCode
	}
	if strings.TrimSpace(src) == "" {
		identity.RespondError(c, protocol.NewAppError(http.StatusUnprocessableEntity, "VALIDATION_ERROR", "referenceSource is required", nil))
		return
	}
	lang := req.Language
	if lang == "" {
		lang = protocol.LangCPP17
	}
	subID, err := h.validation.ValidateVersion(c.Request.Context(), teacher, versionID, lang, src)
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	subIDStr := strconv.FormatUint(subID, 10)
	c.JSON(http.StatusAccepted, gin.H{
		"submissionId":           subIDStr,
		"validationSubmissionId": subIDStr,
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
	c.JSON(http.StatusOK, gin.H{
		"problemId":        strconv.FormatUint(problemID, 10),
		"currentVersionId": strconv.FormatUint(versionID, 10),
	})
}
