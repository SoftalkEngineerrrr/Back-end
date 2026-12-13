package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/SoftalkEngineerrrr/Back-end/internal/exam"
	exammysql "github.com/SoftalkEngineerrrr/Back-end/internal/exam/mysql"
	"github.com/SoftalkEngineerrrr/Back-end/internal/httpx"
	"github.com/SoftalkEngineerrrr/Back-end/internal/identity"
	idmysql "github.com/SoftalkEngineerrrr/Back-end/internal/identity/mysql"
	"github.com/SoftalkEngineerrrr/Back-end/internal/judge"
	judgemysql "github.com/SoftalkEngineerrrr/Back-end/internal/judge/mysql"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/artifact"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/logging"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/mysql"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/rabbitmq"
	"github.com/SoftalkEngineerrrr/Back-end/internal/problem"
	probrepo "github.com/SoftalkEngineerrrr/Back-end/internal/problem/mysql"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
	"github.com/SoftalkEngineerrrr/Back-end/internal/submission"
	submysql "github.com/SoftalkEngineerrrr/Back-end/internal/submission/mysql"
	"github.com/SoftalkEngineerrrr/Back-end/internal/worker"
)

// RunAPI 组装并启动主应用（公开 REST 服务、受限内部服务、Outbox 投递器与恢复调度器，对应 §4.2、§9.1-9.2）。
func RunAPI(ctx context.Context, cfg APIConfig, logger *slog.Logger) error {
	return RunAPIWithPublisher(ctx, cfg, nil, logger)
}

// RunAPIWithPublisher 允许传入自定义 Publisher（例如单机 EMBED_WORKER=true 的内存队列或测试桩）。
func RunAPIWithPublisher(ctx context.Context, cfg APIConfig, customPub rabbitmq.Publisher, logger *slog.Logger) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	db, err := mysql.NewDB(ctx, mysql.Config{
		DSN:             cfg.MySQLDSN,
		MaxOpenConns:    32,
		MaxIdleConns:    8,
		ConnMaxLifetime: 30 * time.Minute,
	})
	if err != nil {
		return err
	}
	defer db.Close()

	var pub rabbitmq.Publisher = customPub
	if pub == nil {
		mqClient := rabbitmq.NewClient(rabbitmq.Config{
			URL:           cfg.RabbitMQURL,
			QueueName:     cfg.RabbitMQQueue,
			PrefetchCount: 2,
		}, logger)
		defer mqClient.Close()
		pub = mqClient
	}

	artStore, err := artifact.NewLocalFSStore(cfg.ArtifactDir)
	if err != nil {
		return err
	}

	// 1. 显式构造函数组装仓储与服务（对应 ADR-09）
	auditRepo := logging.NewMySQLAuditRepository()

	idRepo := idmysql.NewRepository(db)
	sessRepo := idmysql.NewSessionRepoAdapter(idRepo)
	idSvc := identity.NewIdentityService(db, idRepo, sessRepo, identity.NewBcryptEncoder(10), auditRepo, []byte(cfg.CSRFSecret), cfg.SessionTTL)

	probRepo := probrepo.NewRepository(db)
	probSvc := problem.NewProblemService(db, probRepo, artStore, auditRepo)

	subRepo := submysql.NewRepository(db, cfg.TrustedEnvDigest)
	subSvc := submission.NewSubmissionService(db, subRepo, subRepo, cfg.TrustedEnvDigest)
	querySvc := submission.NewAuthorizedQueryService(subRepo, artStore)

	valSvc := problem.NewReferenceValidationService(db, probRepo, subSvc)

	examRepo := exammysql.NewRepository(db)
	examSvc := exam.NewExamService(db, examRepo, artStore, auditRepo, cfg.TrustedEnvDigest)
	gradingSvc := exam.NewGradingService(db, examRepo, examRepo, auditRepo)

	judgeRepo := judgemysql.NewRepository(db)
	judgeCoord := judge.NewJudgeCoordinator(db, judgeRepo, artStore, valSvc.OnValidationFinished)
	recoverySvc := judge.NewRecoveryService(db, judgeRepo, auditRepo, valSvc.OnValidationFinished, logger)
	outboxPub := submission.NewOutboxPublisher(db, subRepo, pub, logger)

	// 2. 组装 HTTP 边界处理器
	authHandler := identity.NewAuthHandler(idSvc, cfg.CookieSecure)
	adminUserHandler := identity.NewAdminUserHandler(idSvc, func(ctx context.Context, page, size int) ([]logging.AuditLogView, int64, error) {
		return auditRepo.ListAuditLogs(ctx, db, page, size)
	})
	probHandler := problem.NewProblemHandler(probSvc, valSvc)
	examHandler := exam.NewExamHandler(examSvc, gradingSvc)
	subHandler := submission.NewSubmissionHandler(subSvc)
	queryHandler := submission.NewQueryHandler(querySvc)
	internalJudgeHandler := judge.NewInternalJudgeHandler(judgeCoord, cfg.WorkerServiceToken)
	adminJudgeHandler := judge.NewAdminJudgeHandler(recoverySvc)

	// 3. 配置公开路由（/api/v1）与受限内网路由（/internal/v1）
	publicRouter := newBaseRouter(logger, cfg.TrustedProxies)
	publicRouter.Use(maxBodyBytesMiddleware(4 << 20)) // 公开接口请求体上限 4 MiB（ISSUE-018）
	registerPublicRoutes(publicRouter, authHandler, adminUserHandler, probHandler, examHandler, subHandler, queryHandler, adminJudgeHandler)

	internalRouter := newBaseRouter(logger, cfg.TrustedProxies)
	registerInternalRoutes(internalRouter, internalJudgeHandler)

	publicSrv := &http.Server{
		Addr:              cfg.PublicAddr,
		Handler:           publicRouter,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	internalSrv := &http.Server{
		Addr:              cfg.InternalAddr,
		Handler:           internalRouter,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	// 4. 启动后台受监督循环（Outbox + Recovery + 孤立临时制品清理）与 HTTP 服务
	bgCtx, bgCancel := context.WithCancel(ctx)
	var wg sync.WaitGroup

	wg.Add(3)
	go func() {
		defer wg.Done()
		outboxPub.Run(bgCtx)
	}()
	go func() {
		defer wg.Done()
		recoverySvc.Run(bgCtx)
	}()
	go func() {
		defer wg.Done()
		runOrphanArtifactCleanup(bgCtx, artStore, logger)
	}()

	errCh := make(chan error, 2)
	go func() {
		logger.Info("public API server listening", "addr", cfg.PublicAddr)
		if err := publicSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("public server: %w", err)
		}
	}()
	go func() {
		logger.Info("internal API server listening", "addr", cfg.InternalAddr)
		if err := internalSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("internal server: %w", err)
		}
	}()

	var serveErr error
	select {
	case <-ctx.Done():
		logger.Info("shutdown signal received, draining API servers")
	case err := <-errCh:
		logger.Error("API server failed, initiating graceful shutdown", "error", err)
		serveErr = err
	}

	// 停机时无论正常信号还是单侧监听失败，均统一关闭双 Server 并等待后台循环退出（ISSUE-034）
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := publicSrv.Shutdown(shutdownCtx); err != nil {
		logger.Warn("public server shutdown error", "error", err)
	}
	if err := internalSrv.Shutdown(shutdownCtx); err != nil {
		logger.Warn("internal server shutdown error", "error", err)
	}
	bgCancel()
	wg.Wait()
	return serveErr
}

func runOrphanArtifactCleanup(ctx context.Context, store artifact.Store, logger *slog.Logger) {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := store.CleanupOrphanTemp(ctx, 30*time.Minute); err != nil && ctx.Err() == nil {
				logger.Warn("cleanup orphan temp artifacts failed", "error", err)
			}
		}
	}
}

// RunWorker 组装并启动独立 Go 评测执行器（对应 §4.2、§9.1-9.2）。
func RunWorker(ctx context.Context, cfg WorkerConfig, logger *slog.Logger) error {
	return RunWorkerWithConsumer(ctx, cfg, nil, logger)
}

// RunWorkerWithConsumer 允许传入自定义 Consumer（例如单机 EMBED_WORKER=true 的内存队列）。
func RunWorkerWithConsumer(ctx context.Context, cfg WorkerConfig, customConsumer rabbitmq.Consumer, logger *slog.Logger) error {
	if strings.TrimSpace(cfg.ServiceToken) == "" {
		return fmt.Errorf("WORKER_SERVICE_TOKEN is required")
	}
	sandbox, err := worker.NewSandboxAdapter(worker.SandboxConfig{
		Mode:      cfg.SandboxMode,
		BoxIDBase: cfg.IsolateBoxIDBase,
		SlotCount: cfg.SlotCount,
		Env:       cfg.AppEnv,
	})
	if err != nil {
		return fmt.Errorf("init sandbox adapter: %w", err)
	}
	var cons rabbitmq.Consumer = customConsumer
	if cons == nil {
		mqClient := rabbitmq.NewClient(rabbitmq.Config{
			URL:           cfg.RabbitMQURL,
			QueueName:     cfg.RabbitMQQueue,
			PrefetchCount: cfg.SlotCount,
		}, logger)
		defer mqClient.Close()
		cons = mqClient
	}

	client := worker.NewHTTPJudgeClient(cfg.InternalBaseURL, cfg.ServiceToken, cfg.InternalTimeout)
	checker := worker.DefaultOutputChecker{}
	orchestrator := worker.NewJudgeOrchestrator(cfg.WorkerID, client, sandbox, checker, logger)
	consumer := worker.NewQueueConsumer(cons, orchestrator, cfg.SlotCount, logger)

	logger.Info("judge worker started", "workerId", cfg.WorkerID, "slots", cfg.SlotCount, "sandboxMode", cfg.SandboxMode, "boxIdBase", cfg.IsolateBoxIDBase, "env", cfg.AppEnv)
	return consumer.Run(ctx)
}

func newBaseRouter(logger *slog.Logger, trustedProxies []string) *gin.Engine {
	r := gin.New()
	if err := r.SetTrustedProxies(trustedProxies); err != nil && logger != nil {
		logger.Warn("set trusted proxies failed", "error", err)
	}
	r.Use(requestIDMiddleware())
	r.Use(gin.CustomRecovery(func(c *gin.Context, recovered any) {
		logging.FromContext(c.Request.Context(), logger).Error("panic recovered", "panic", recovered)
		httpx.RespondError(c, protocol.NewAppError(http.StatusInternalServerError, "INTERNAL_ERROR", "internal server error", nil))
		c.Abort()
	}))
	return r
}

func maxBodyBytesMiddleware(maxBytes int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		switch c.Request.Method {
		case http.MethodPost, http.MethodPut, http.MethodPatch:
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes)
		}
		c.Next()
	}
}

// requestIDMiddleware 仅接受合法 UUID 格式的 X-Request-Id，否则重新生成 UUIDv4，防止非法长串击穿 audit_log CHAR(36)（ISSUE-013）。
func requestIDMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		reqID := strings.TrimSpace(c.GetHeader("X-Request-Id"))
		if parsed, err := uuid.Parse(reqID); err == nil {
			reqID = parsed.String()
		} else {
			reqID = uuid.NewString()
		}
		ctx := logging.WithRequestID(c.Request.Context(), reqID)
		c.Request = c.Request.WithContext(ctx)
		c.Header("X-Request-Id", reqID)
		c.Next()
	}
}

func registerPublicRoutes(
	r *gin.Engine,
	auth *identity.AuthHandler,
	adminUser *identity.AdminUserHandler,
	prob *problem.ProblemHandler,
	ex *exam.ExamHandler,
	sub *submission.SubmissionHandler,
	query *submission.QueryHandler,
	adminJudge *judge.AdminJudgeHandler,
) {
	r.GET("/api/v1/health", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})

	v1 := r.Group("/api/v1")
	v1.POST("/auth/login", auth.Login)

	authed := v1.Group("")
	authed.Use(auth.AuthMiddleware(), auth.CSRFMiddleware())
	{
		authed.POST("/auth/logout", auth.Logout)
		authed.GET("/me", auth.Me)

		// 公开练习与通用提交查询
		authed.GET("/problems", prob.ListPublic)
		authed.GET("/problems/:id", prob.GetPublic)
		authed.POST("/submissions", sub.Submit)
		authed.GET("/submissions", query.List)
		authed.GET("/submissions/:id", query.Get)

		// 考生与考试入口
		authed.GET("/exams", ex.ListExams)
		authed.GET("/exams/:id", ex.GetExam)
		authed.POST("/exams/:id/enter", ex.EnterExam)
		authed.GET("/exams/:id/problems/:problemId", ex.GetExamProblem)
		authed.GET("/exams/:id/my-grade", ex.GetMyGrade)

		// 教师端路由（教师或管理员可访问，细粒度资源归属在服务层二次校验）
		teacher := authed.Group("/teacher")
		teacher.Use(identity.RequireRoles(protocol.RoleTeacher, protocol.RoleAdmin))
		{
			teacher.GET("/problems", prob.ListTeacherProblems)
			teacher.POST("/problems", prob.Create)
			teacher.POST("/problems/:id/versions", prob.ForkVersion)
			teacher.GET("/problem-versions/:id", prob.GetVersion)
			teacher.PUT("/problem-versions/:id", prob.UpdateVersion)
			teacher.POST("/problem-versions/:id/cases", prob.UploadCase)
			teacher.POST("/problem-versions/:id/validate", prob.ValidateVersion)
			teacher.POST("/problems/:id/publish", prob.Publish)
			teacher.GET("/ready-versions", prob.ListReadyVersions)
			teacher.GET("/students", adminUser.ListStudents)

			teacher.GET("/papers", ex.ListPapers)
			teacher.GET("/papers/:id", ex.GetPaper)
			teacher.POST("/papers", ex.CreatePaper)
			teacher.PUT("/papers/:id/items", ex.UpdatePaperItems)

			teacher.GET("/exams", ex.ListTeacherExams)
			teacher.GET("/exams/:id", ex.GetTeacherExam)
			teacher.POST("/exams", ex.CreateExam)
			teacher.PUT("/exams/:id/members", ex.SetMembers)
			teacher.GET("/exams/:id/publish-check", ex.CheckPublish)
			teacher.POST("/exams/:id/publish", ex.PublishExam)
			teacher.POST("/exams/:id/cancel", ex.CancelExam)
			teacher.GET("/exams/:id/grades", ex.PreviewGrades)
			teacher.POST("/exams/:id/grades/publish", ex.PublishGrades)
		}

		// 管理员运维与审计路由
		admin := authed.Group("/admin")
		admin.Use(identity.RequireRoles(protocol.RoleAdmin))
		{
			admin.GET("/users", adminUser.ListUsers)
			admin.POST("/users", adminUser.CreateUser)
			admin.PATCH("/users/:id/status", adminUser.UpdateUserStatus)
			admin.GET("/judge/tasks", adminJudge.ListTasks)
			admin.POST("/submissions/:id/recover", adminJudge.RecoverSubmission)
			admin.GET("/audit", adminUser.ListAudit)
		}
	}
}

func registerInternalRoutes(r *gin.Engine, h *judge.InternalJudgeHandler) {
	internal := r.Group("/internal/v1")
	internal.Use(h.WorkerAuthMiddleware())
	{
		internal.POST("/attempts/:id/claim", h.Claim)
		internal.POST("/attempts/:id/heartbeat", h.Heartbeat)
		internal.POST("/attempts/:id/phase", h.UpdatePhase)
		internal.GET("/attempts/:id/artifacts/:caseId/:kind", h.DownloadArtifact)
		internal.POST("/attempts/:id/result", h.ReportResult)
		internal.POST("/attempts/:id/infra-failure", h.ReportInfraFailure)
	}
}
