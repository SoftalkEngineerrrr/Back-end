package exam

import (
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/SoftalkEngineerrrr/Back-end/internal/identity"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// ExamHandler 处理试卷、考试与成绩 REST 接口（对应 §4.7、§6.1）。
type ExamHandler struct {
	exams   *ExamService
	grading *GradingService
}

// NewExamHandler 创建考试模块边界处理器。
func NewExamHandler(exams *ExamService, grading *GradingService) *ExamHandler {
	return &ExamHandler{exams: exams, grading: grading}
}

type createPaperRequest struct {
	Title string `json:"title" binding:"required,max=200"`
}

// CreatePaper 处理 POST /api/v1/teacher/papers。
func (h *ExamHandler) CreatePaper(c *gin.Context) {
	teacher, _ := identity.PrincipalFromGin(c)
	var req createPaperRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	p, err := h.exams.CreatePaper(c.Request.Context(), teacher, req.Title)
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"paperId": strconv.FormatUint(p.ID, 10), "status": p.Status, "revision": p.Revision})
}

type paperItemDTO struct {
	ProblemVersionID string `json:"problemVersionId" binding:"required"`
	Ordinal          uint16 `json:"ordinal" binding:"required"`
	FullScore        string `json:"fullScore" binding:"required"`
}

type updatePaperItemsRequest struct {
	Revision uint32         `json:"revision"`
	Items    []paperItemDTO `json:"items" binding:"required"`
}

// UpdatePaperItems 处理 PUT /api/v1/teacher/papers/{id}/items。
func (h *ExamHandler) UpdatePaperItems(c *gin.Context) {
	teacher, _ := identity.PrincipalFromGin(c)
	paperID, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	var req updatePaperItemsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	items := make([]PaperItem, 0, len(req.Items))
	for _, it := range req.Items {
		vid, err := strconv.ParseUint(it.ProblemVersionID, 10, 64)
		if err != nil {
			identity.RespondError(c, protocol.ErrValidation)
			return
		}
		items = append(items, PaperItem{
			ProblemVersionID: vid,
			Ordinal:          it.Ordinal,
			FullScore:        it.FullScore,
		})
	}
	if err := h.exams.UpdatePaperItems(c.Request.Context(), teacher, paperID, req.Revision, items); err != nil {
		identity.RespondError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

type createExamRequest struct {
	PaperID string    `json:"paperId" binding:"required"`
	Title   string    `json:"title" binding:"required,max=200"`
	StartAt time.Time `json:"startAt" binding:"required"`
	EndAt   time.Time `json:"endAt" binding:"required"`
}

// CreateExam 处理 POST /api/v1/teacher/exams。
func (h *ExamHandler) CreateExam(c *gin.Context) {
	teacher, _ := identity.PrincipalFromGin(c)
	var req createExamRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	paperID, err := strconv.ParseUint(req.PaperID, 10, 64)
	if err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	e, err := h.exams.CreateExam(c.Request.Context(), teacher, paperID, req.Title, req.StartAt, req.EndAt)
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"examId": strconv.FormatUint(e.ID, 10), "state": e.State})
}

type setMembersRequest struct {
	UserIDs []string `json:"userIds" binding:"required"`
}

// SetMembers 处理 PUT /api/v1/teacher/exams/{id}/members。
func (h *ExamHandler) SetMembers(c *gin.Context) {
	teacher, _ := identity.PrincipalFromGin(c)
	examID, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	var req setMembersRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	ids := make([]uint64, 0, len(req.UserIDs))
	for _, raw := range req.UserIDs {
		uid, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			identity.RespondError(c, protocol.ErrValidation)
			return
		}
		ids = append(ids, uid)
	}
	if err := h.exams.SetExamMembers(c.Request.Context(), teacher, examID, ids); err != nil {
		identity.RespondError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// PublishExam 处理 POST /api/v1/teacher/exams/{id}/publish。
func (h *ExamHandler) PublishExam(c *gin.Context) {
	teacher, _ := identity.PrincipalFromGin(c)
	examID, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	if err := h.exams.PublishExam(c.Request.Context(), teacher, examID); err != nil {
		identity.RespondError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

type cancelExamRequest struct {
	Reason string `json:"reason" binding:"required"`
}

// CancelExam 处理 POST /api/v1/teacher/exams/{id}/cancel。
func (h *ExamHandler) CancelExam(c *gin.Context) {
	teacher, _ := identity.PrincipalFromGin(c)
	examID, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	var req cancelExamRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	if err := h.exams.CancelExam(c.Request.Context(), teacher, examID, req.Reason); err != nil {
		identity.RespondError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// ListExams 处理 GET /api/v1/exams。
func (h *ExamHandler) ListExams(c *gin.Context) {
	p, _ := identity.PrincipalFromGin(c)
	exams, dbNow, err := h.exams.ListExams(c.Request.Context(), p)
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	out := make([]gin.H, 0, len(exams))
	for _, e := range exams {
		out = append(out, gin.H{
			"id":        strconv.FormatUint(e.ID, 10),
			"title":     e.Title,
			"state":     e.EffectiveState(dbNow),
			"startAt":   e.StartAt.UTC().Format(time.RFC3339),
			"endAt":     e.EndAt.UTC().Format(time.RFC3339),
			"serverNow": dbNow.UTC().Format(time.RFC3339),
		})
	}
	c.JSON(http.StatusOK, gin.H{"items": out})
}

// GetExam 处理 GET /api/v1/exams/{id}。
func (h *ExamHandler) GetExam(c *gin.Context) {
	p, _ := identity.PrincipalFromGin(c)
	examID, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	e, dbNow, err := h.exams.GetExam(c.Request.Context(), p, examID)
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"id":             strconv.FormatUint(e.ID, 10),
		"title":          e.Title,
		"state":          e.EffectiveState(dbNow),
		"startAt":        e.StartAt.UTC().Format(time.RFC3339),
		"endAt":          e.EndAt.UTC().Format(time.RFC3339),
		"serverNow":      dbNow.UTC().Format(time.RFC3339),
		"feedbackPolicy": e.FeedbackPolicy,
	})
}

// EnterExam 处理 POST /api/v1/exams/{id}/enter。
func (h *ExamHandler) EnterExam(c *gin.Context) {
	p, _ := identity.PrincipalFromGin(c)
	examID, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	rec, items, dbNow, err := h.exams.EnterExam(c.Request.Context(), p, examID)
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"examRecordId": strconv.FormatUint(rec.ID, 10),
		"serverNow":    dbNow.UTC().Format(time.RFC3339),
		"paperItems":   items,
	})
}

// GetExamProblem 处理 GET /api/v1/exams/{id}/problems/{problemId}。
func (h *ExamHandler) GetExamProblem(c *gin.Context) {
	p, _ := identity.PrincipalFromGin(c)
	examID, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	problemID, err := strconv.ParseUint(c.Param("problemId"), 10, 64)
	if err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	detail, err := h.exams.GetExamProblem(c.Request.Context(), p, examID, problemID)
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, detail)
}

// PreviewGrades 处理 GET /api/v1/teacher/exams/{id}/grades。
func (h *ExamHandler) PreviewGrades(c *gin.Context) {
	teacher, _ := identity.PrincipalFromGin(c)
	examID, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	preview, err := h.grading.PreviewGrades(c.Request.Context(), teacher, examID)
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, preview)
}

// PublishGrades 处理 POST /api/v1/teacher/exams/{id}/grades/publish。
func (h *ExamHandler) PublishGrades(c *gin.Context) {
	teacher, _ := identity.PrincipalFromGin(c)
	examID, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	if err := h.grading.PublishGrades(c.Request.Context(), teacher, examID); err != nil {
		identity.RespondError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// GetMyGrade 处理 GET /api/v1/exams/{id}/my-grade。
func (h *ExamHandler) GetMyGrade(c *gin.Context) {
	p, _ := identity.PrincipalFromGin(c)
	examID, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		identity.RespondError(c, protocol.ErrValidation)
		return
	}
	view, err := h.grading.GetMyGrade(c.Request.Context(), p, examID)
	if err != nil {
		identity.RespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, view)
}
