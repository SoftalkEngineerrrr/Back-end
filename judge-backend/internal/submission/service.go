package submission

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/artifact"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/logging"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/mysql"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/rabbitmq"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

const (
	outboxScanInterval  = time.Second
	outboxLeaseDuration = 15 * time.Second
	outboxBatchSize     = 20
	outboxRetryDelay    = 5 * time.Second
)

// SubmissionService 协调代码提交准入、幂等校验、配额串行化与 Outbox 持久化（对应 UC-04、A01、S01、D02）。
type SubmissionService struct {
	db        *sqlx.DB
	repo      SubmissionRepository
	resolver  SubmissionContextResolver
	policy    SubmissionPolicy
	envDigest string
}

// NewSubmissionService 构造提交应用服务。
func NewSubmissionService(db *sqlx.DB, repo SubmissionRepository, resolver SubmissionContextResolver, envDigest string) *SubmissionService {
	return &SubmissionService{
		db:        db,
		repo:      repo,
		resolver:  resolver,
		policy:    SubmissionPolicy{},
		envDigest: envDigest,
	}
}

// Submit 实现 A01 与 S01 正式提交与可靠投递流程（先 D1 纯参数校验 -> 查幂等 -> 锁守卫与用户 -> 事务内复查幂等 -> 写入 submission/attempt/outbox）。
func (s *SubmissionService) Submit(ctx context.Context, userID uint64, cmd SubmitCommand, idempotencyKey string) (*SubmitResult, error) {
	parsedKey, err := uuid.Parse(strings.TrimSpace(idempotencyKey))
	if err != nil {
		return nil, fmt.Errorf("%w: Idempotency-Key must be a valid UUID", protocol.ErrValidation)
	}
	idempotencyKey = parsedKey.String()

	// ISSUE-015: 将无状态 D1 纯参数校验提前到获取全局 system_guard 单行锁之前，避免非法请求争抢全局锁
	if len(cmd.SourceCode) == 0 || len(cmd.SourceCode) > protocol.MaxSourceCodeBytes || strings.TrimSpace(cmd.SourceCode) == "" {
		return nil, fmt.Errorf("%w: sourceCode must be 1..%d bytes", protocol.ErrValidation, protocol.MaxSourceCodeBytes)
	}
	if !protocol.IsSupportedLanguage(cmd.Language) {
		return nil, fmt.Errorf("%w: unsupported language", protocol.ErrValidation)
	}

	reqHash := ComputeRequestHash(cmd)
	reqID := logging.RequestIDFromContext(ctx)

	// 1. 事务前幂等快速检查（对应 A01）
	if existing, err := s.repo.FindByUserAndKey(ctx, s.db, userID, idempotencyKey); err == nil {
		if existing.RequestHash != reqHash {
			return nil, protocol.ErrIdempotencyConflict
		}
		return &SubmitResult{
			SubmissionID: strconv.FormatUint(existing.ID, 10),
			Status:       existing.Status,
			AcceptedAt:   existing.AcceptedAt.UTC(),
			PollAfterMS:  protocol.DefaultPollAfterMS,
			RequestID:    reqID,
		}, nil
	} else if !errors.Is(err, protocol.ErrNotFound) {
		return nil, err
	}

	// 2. 显式短事务：按全局统一锁序 system_guard -> app_user -> exam -> problem -> problem_version 串行检查与写入（对应 §4.8.1、ISSUE-005）
	var created *Submission
	err = mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		lastSubmitAt, userPending, maxGlobal, globalPending, err := s.repo.LockUserAndGuardForSubmit(ctx, tx, userID)
		if err != nil {
			return err
		}
		// 事务内复查幂等记录（对应 A01、S01）
		if existing, err := s.repo.FindByUserAndKey(ctx, tx, userID, idempotencyKey); err == nil {
			if existing.RequestHash != reqHash {
				return protocol.ErrIdempotencyConflict
			}
			created = existing
			return nil
		} else if !errors.Is(err, protocol.ErrNotFound) {
			return err
		}

		dbNow, err := mysql.NowUTC(ctx, tx)
		if err != nil {
			return err
		}
		resolved, err := s.resolver.ResolveForSubmit(ctx, tx, userID, cmd, dbNow)
		if err != nil {
			return err
		}

		authCtx := SubmissionAuthContext{
			HasProblemAccess:   resolved.HasProblemAccess,
			IsExamContext:      cmd.ExamID != nil,
			IsExamMember:       resolved.IsExamMember,
			ExamWindowOpen:     resolved.ExamWindowOpen,
			AllowedLanguages:   resolved.AllowedLanguages,
			UserPendingCount:   userPending,
			GlobalPendingCount: globalPending,
			MaxGlobalPending:   maxGlobal,
			LastSubmitAt:       lastSubmitAt,
		}
		if err := s.policy.Validate(cmd, authCtx, dbNow); err != nil {
			return err
		}

		var examRecordID *uint64
		if resolved.ContextType == protocol.ContextExam {
			recID, err := s.resolver.EnsureExamRecord(ctx, tx, *resolved.ExamID, userID, dbNow)
			if err != nil {
				return err
			}
			examRecordID = &recID
		}

		sub := &Submission{
			UserID:             userID,
			ContextType:        resolved.ContextType,
			ProblemVersionID:   resolved.ProblemVersionID,
			ExamRecordID:       examRecordID,
			PaperItemID:        resolved.PaperItemID,
			Language:           cmd.Language,
			SourceCode:         cmd.SourceCode,
			SourceHash:         ComputeSourceHash(cmd.SourceCode),
			IdempotencyKey:     idempotencyKey,
			RequestHash:        reqHash,
			EnvironmentDigest:  resolved.EnvironmentDigest,
			VersionContentHash: resolved.VersionContentHash,
			Status:             protocol.SubmissionQueued,
			AcceptedAt:         dbNow,
		}
		if _, err := s.repo.SaveWithAttemptAndOutbox(ctx, tx, sub, dbNow); err != nil {
			return err
		}
		created = sub
		return nil
	})
	if err != nil {
		return nil, err
	}

	return &SubmitResult{
		SubmissionID: strconv.FormatUint(created.ID, 10),
		Status:       created.Status,
		AcceptedAt:   created.AcceptedAt.UTC(),
		PollAfterMS:  protocol.DefaultPollAfterMS,
		RequestID:    reqID,
	}, nil
}

// LockQuotaForValidation 在 ValidateVersion 锁题前先按全局锁序锁定 system_guard -> app_user 并检查全局容量（ISSUE-005）。
func (s *SubmissionService) LockQuotaForValidation(ctx context.Context, tx *sqlx.Tx, teacherID uint64) error {
	_, _, maxGlobal, globalPending, err := s.repo.LockUserAndGuardForSubmit(ctx, tx, teacherID)
	if err != nil {
		return err
	}
	if maxGlobal > 0 && globalPending >= maxGlobal {
		return protocol.ErrCapacityExceeded
	}
	return nil
}

// EnqueueValidation 实现 problem.ValidationEnqueuer 接口，在教师触发版本校验时同事务创建 VALIDATION 提交与 Outbox（对应 §5.3.4、§5.3.16、ISSUE-005）。
// 调用方须在锁定 problem/problem_version 前先调用 LockQuotaForValidation。
func (s *SubmissionService) EnqueueValidation(
	ctx context.Context,
	tx *sqlx.Tx,
	teacherID, problemVersionID uint64,
	language protocol.Language,
	sourceCode, versionContentHash string,
) (uint64, error) {
	if len(sourceCode) == 0 || len(sourceCode) > protocol.MaxSourceCodeBytes {
		return 0, fmt.Errorf("%w: reference sourceCode must be 1..%d bytes", protocol.ErrValidation, protocol.MaxSourceCodeBytes)
	}
	dbNow, err := mysql.NowUTC(ctx, tx)
	if err != nil {
		return 0, err
	}
	idemKey := uuid.NewString()
	sub := &Submission{
		UserID:             teacherID,
		ContextType:        protocol.ContextValidation,
		ProblemVersionID:   problemVersionID,
		Language:           language,
		SourceCode:         sourceCode,
		SourceHash:         ComputeSourceHash(sourceCode),
		IdempotencyKey:     idemKey,
		RequestHash:        ComputeRequestHash(SubmitCommand{ProblemID: problemVersionID, Language: language, SourceCode: sourceCode}),
		EnvironmentDigest:  s.envDigest,
		VersionContentHash: versionContentHash,
		Status:             protocol.SubmissionQueued,
		AcceptedAt:         dbNow,
	}
	if _, err := s.repo.SaveWithAttemptAndOutbox(ctx, tx, sub, dbNow); err != nil {
		return 0, err
	}
	return sub.ID, nil
}

// AuthorizedQueryService 处理带对象级权限与反馈策略过滤的提交查询（对应 UC-05、R04、S04、BR-07、BR-08、BR-12）。
type AuthorizedQueryService struct {
	repo      SubmissionRepository
	artifacts artifact.Store
}

// NewAuthorizedQueryService 构造授权查询服务。
func NewAuthorizedQueryService(repo SubmissionRepository, artifacts artifact.Store) *AuthorizedQueryService {
	return &AuthorizedQueryService{repo: repo, artifacts: artifacts}
}

// QuerySubmission 校验对象级权限并按练习/考试反馈策略剔除隐藏测试数据（对应 S04、BR-07、BR-08、BR-12）。
func (s *AuthorizedQueryService) QuerySubmission(ctx context.Context, principal *protocol.Principal, submissionID uint64) (*SubmissionView, error) {
	rec, err := s.repo.FindViewDetail(ctx, submissionID)
	if err != nil {
		if errors.Is(err, protocol.ErrNotFound) {
			return nil, protocol.ErrNotFound
		}
		return nil, fmt.Errorf("find submission detail: %w", err)
	}
	isOwner := rec.UserID == principal.UserID
	isExamTeacher := principal.Role == protocol.RoleTeacher && rec.ExamOwnerID != nil && *rec.ExamOwnerID == principal.UserID
	isAdmin := principal.Role == protocol.RoleAdmin
	if !isOwner && !isExamTeacher && !isAdmin {
		return nil, protocol.ErrNotFound // 他人无权访问统一返回 404，避免探测（UC-05、S04）
	}

	var examIDStr *string
	if rec.ExamID != nil {
		str := strconv.FormatUint(*rec.ExamID, 10)
		examIDStr = &str
	}

	pollAfter := 0
	if rec.Status == protocol.SubmissionQueued || rec.Status == protocol.SubmissionRunning || rec.Status == protocol.SubmissionRetryWait {
		pollAfter = protocol.DefaultPollAfterMS
	}

	attempts := make([]AttemptView, 0, len(rec.Attempts))
	for _, a := range rec.Attempts {
		if !isAdmin {
			// ISSUE-028: 非管理员视角脱敏内部 Worker 拓扑与基础设施错误码，避免暴露集群细节
			a.WorkerID = nil
			a.LeaseUntil = nil
			a.InfraErrorCode = nil
		}
		attempts = append(attempts, a)
	}

	view := &SubmissionView{
		ID:                 strconv.FormatUint(rec.ID, 10),
		ProblemID:          strconv.FormatUint(rec.ProblemID, 10),
		ProblemTitle:       rec.ProblemTitle,
		ExamID:             examIDStr,
		ExamTitle:          rec.ExamTitle,
		ContextType:        rec.ContextType,
		Language:           rec.Language,
		Status:             rec.Status,
		Phase:              rec.ActivePhase,
		Verdict:            rec.FinalVerdict,
		AcceptedAt:         rec.AcceptedAt.UTC(),
		UpdatedAt:          rec.UpdatedAt.UTC(),
		FinishedAt:         utcTimePtr(rec.FinishedAt),
		RetryAt:            utcTimePtr(rec.RetryAt),
		RetryCount:         rec.RetryCount,
		VersionNo:          rec.VersionNo,
		VersionContentHash: rec.VersionContentHash,
		EnvironmentDigest:  rec.EnvironmentDigest,
		Limits:             rec.Limits,
		TotalCaseCount:     rec.TotalCaseCount,
		Cases:              []CaseResultView{},
		Attempts:           attempts,
		PollAfterMS:        pollAfter,
	}

	// BR-11/BR-07: 本人或所属教师可看源码，管理员仅看审计与运维字段
	if isOwner || isExamTeacher {
		view.SourceCode = rec.SourceCode
		view.CompileLog = rec.CompileLog
	}

	// BR-08 / BR-12: 考试中学生仅见阶段与最终判定，不返回逐点细节与隐藏测试点数量
	if rec.ContextType == protocol.ContextExam && isOwner && !isExamTeacher && !isAdmin {
		note := "考试模式遵循 VERDICT_ONLY 反馈策略：仅展示执行阶段与最终判定，不公开测试点数量与逐点细节（BR-12）。"
		view.PolicyNote = &note
		view.TotalCaseCount = 0
		view.Cases = []CaseResultView{}
		return view, nil
	}

	// 练习提交仅在公开样例暴露输入输出差异，严格屏蔽隐藏测试点期望与实际输出（BR-08）
	filtered := make([]CaseResultView, 0, len(rec.Cases))
	for _, c := range rec.Cases {
		if c.IsSample {
			exp := s.readExpectedPreview(ctx, c.ExpectedKey, 4096)
			c.ExpectedOutput = exp
			if c.ActualOutput != nil && len(*c.ActualOutput) >= 4096 {
				c.Truncated = true
			}
		} else {
			c.ExpectedOutput = nil
			c.ActualOutput = nil
			c.Truncated = false
		}
		filtered = append(filtered, c)
	}
	view.Cases = filtered
	if rec.FinalVerdict != nil {
		reason := buildVerdictReason(*rec.FinalVerdict, filtered)
		if reason != "" {
			view.VerdictReason = &reason
		}
	}
	return view, nil
}

func utcTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func (s *AuthorizedQueryService) readExpectedPreview(ctx context.Context, key string, maxBytes int64) *string {
	if s.artifacts == nil || key == "" {
		return nil
	}
	rc, err := s.artifacts.Open(ctx, key)
	if err != nil {
		slog.Warn("open expected artifact preview failed", "objectKey", key, "requestId", logging.RequestIDFromContext(ctx), "error", err)
		return nil
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, maxBytes+4))
	if err != nil {
		slog.Warn("read expected artifact preview failed", "objectKey", key, "requestId", logging.RequestIDFromContext(ctx), "error", err)
		return nil
	}
	str := protocol.TruncateUTF8Bytes(string(b), int(maxBytes))
	return &str
}

func buildVerdictReason(verdict protocol.Verdict, cases []CaseResultView) string {
	switch verdict {
	case protocol.VerdictAC:
		return fmt.Sprintf("全部 %d 个测试点通过", len(cases))
	case protocol.VerdictCE:
		return "代码编译失败，请查看编译日志"
	case protocol.VerdictSystemError:
		return "评测基础设施故障（不计入学生错误），可联系管理员人工恢复"
	default:
		for _, c := range cases {
			if c.Verdict != protocol.VerdictAC {
				return fmt.Sprintf("在第 #%d 个测试点出现 %s", c.Ordinal, c.Verdict)
			}
		}
		return string(verdict)
	}
}

// ListSubmissions 查询当前用户的提交历史或教师所属考试提交列表（对应 §6.1 GET /submissions）。
func (s *AuthorizedQueryService) ListSubmissions(ctx context.Context, principal *protocol.Principal, filter ListFilter) ([]SubmissionListItemDTO, int64, error) {
	filter.ViewerUserID = principal.UserID
	filter.ViewerRole = principal.Role
	return s.repo.ListViews(ctx, filter)
}

// OutboxPublisher 作为受监督的后台循环运行，将 outbox_event 投递到 RabbitMQ（对应 S01、§4.2、§4.8.2）。
type OutboxPublisher struct {
	db     *sqlx.DB
	repo   OutboxRepository
	mq     rabbitmq.Publisher
	logger *slog.Logger
}

// NewOutboxPublisher 创建 Outbox 后台投递器。
func NewOutboxPublisher(db *sqlx.DB, repo OutboxRepository, mq rabbitmq.Publisher, logger *slog.Logger) *OutboxPublisher {
	return &OutboxPublisher{db: db, repo: repo, mq: mq, logger: logger}
}

// Run 每秒扫描一次待投递事件并在得到 Publisher Confirm 后标记 SENT（对应 §4.8.2）。
func (p *OutboxPublisher) Run(ctx context.Context) {
	ticker := time.NewTicker(outboxScanInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.PublishOnce(ctx)
		}
	}
}

// PublishOnce 执行一轮 Outbox 领取与投递（便于集成测试直接驱动）。
func (p *OutboxPublisher) PublishOnce(ctx context.Context) {
	dbNow, err := mysql.NowUTC(ctx, p.db)
	if err != nil {
		p.logger.Error("outbox query db time failed", "error", err)
		return
	}
	token := uuid.NewString()
	leaseUntil := dbNow.Add(outboxLeaseDuration)
	events, err := p.repo.ClaimPendingBatch(ctx, token, dbNow, leaseUntil, outboxBatchSize)
	if err != nil {
		p.logger.Error("outbox claim batch failed", "error", err)
		return
	}
	for _, ev := range events {
		if ctx.Err() != nil {
			return
		}
		msg := protocol.OutboxMessage{
			EventID:       strconv.FormatUint(ev.ID, 10),
			AttemptID:     strconv.FormatUint(ev.JudgeAttemptID, 10),
			SchemaVersion: ev.SchemaVersion,
			CreatedAt:     ev.CreatedAt,
		}
		if err := p.mq.Publish(ctx, msg); err != nil {
			p.logger.Warn("outbox publish failed, rescheduling", "eventId", ev.ID, "attemptId", ev.JudgeAttemptID, "error", err)
			nextAt := dbNow.Add(outboxRetryDelay)
			if rerr := p.repo.RescheduleOnError(ctx, ev.ID, token, nextAt); rerr != nil {
				p.logger.Warn("outbox reschedule failed", "eventId", ev.ID, "error", rerr)
			}
			continue
		}
		sentAt, err := mysql.NowUTC(ctx, p.db)
		if err != nil {
			sentAt = dbNow
		}
		if err := p.repo.MarkSent(ctx, ev.ID, token, sentAt); err != nil {
			p.logger.Warn("outbox mark sent failed", "eventId", ev.ID, "error", err)
		}
	}
}
