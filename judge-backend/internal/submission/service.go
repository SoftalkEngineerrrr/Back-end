package submission

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/SoftalkEngineerrrr/Back-end/internal/identity"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/mysql"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/rabbitmq"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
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

// Submit 实现 A01 与 S01 正式提交与可靠投递流程（先查幂等 -> 锁用户与守卫 -> 事务内复查幂等 -> 写入 submission/attempt/outbox）。
func (s *SubmissionService) Submit(ctx context.Context, userID uint64, cmd SubmitCommand, idempotencyKey string) (*SubmitResult, error) {
	if _, err := uuid.Parse(idempotencyKey); err != nil {
		return nil, fmt.Errorf("%w: Idempotency-Key must be a valid UUID", protocol.ErrValidation)
	}
	reqHash := ComputeRequestHash(cmd)

	// 1. 事务前幂等快速检查（对应 A01）
	if existing, err := s.repo.FindByUserAndKey(ctx, s.db, userID, idempotencyKey); err == nil {
		if existing.RequestHash != reqHash {
			return nil, protocol.ErrIdempotencyConflict
		}
		return &SubmitResult{
			SubmissionID: strconv.FormatUint(existing.ID, 10),
			Status:       existing.Status,
			AcceptedAt:   existing.AcceptedAt,
			PollAfterMS:  2000,
		}, nil
	} else if !errors.Is(err, protocol.ErrNotFound) {
		return nil, err
	}

	// 2. 显式短事务：按固定锁序 user -> system_guard -> exam -> problem_version 串行检查与写入（对应 §4.8.1）
	var created *Submission
	err := mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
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
			UserPendingCount:   userPending,
			GlobalPendingCount: globalPending,
			MaxGlobalPending:   maxGlobal,
			LastSubmitAt:       lastSubmitAt,
		}
		if err := s.policy.Validate(cmd, authCtx, dbNow); err != nil {
			return err
		}

		// 若考试尚无 exam_record，在资格通过后同事务自动补建（对应 §4.8.1）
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
		AcceptedAt:   created.AcceptedAt,
		PollAfterMS:  2000,
	}, nil
}

// EnqueueValidation 实现 problem.ValidationEnqueuer 接口，在教师触发版本校验时同事务创建 VALIDATION 提交与 Outbox（对应 §5.3.4、§5.3.16）。
func (s *SubmissionService) EnqueueValidation(
	ctx context.Context,
	tx *sqlx.Tx,
	teacherID, problemVersionID uint64,
	language protocol.Language,
	sourceCode, versionContentHash string,
) (uint64, error) {
	if len(sourceCode) == 0 || len(sourceCode) > 65536 {
		return 0, fmt.Errorf("%w: reference sourceCode must be 1..65536 bytes", protocol.ErrValidation)
	}
	_, _, maxGlobal, globalPending, err := s.repo.LockUserAndGuardForSubmit(ctx, tx, teacherID)
	if err != nil {
		return 0, err
	}
	if maxGlobal > 0 && globalPending >= maxGlobal {
		return 0, protocol.ErrCapacityExceeded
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
	repo SubmissionRepository
}

// NewAuthorizedQueryService 构造授权查询服务。
func NewAuthorizedQueryService(repo SubmissionRepository) *AuthorizedQueryService {
	return &AuthorizedQueryService{repo: repo}
}

// QuerySubmission 校验对象级权限并按练习/考试反馈策略剔除隐藏测试数据（对应 S04、BR-07、BR-08、BR-12）。
func (s *AuthorizedQueryService) QuerySubmission(ctx context.Context, principal *identity.AuthPrincipal, submissionID uint64) (*SubmissionView, error) {
	rec, err := s.repo.FindViewDetail(ctx, submissionID)
	if err != nil {
		return nil, protocol.ErrNotFound
	}
	isOwner := rec.UserID == principal.UserID
	isExamTeacher := principal.Role == protocol.RoleTeacher && rec.ExamOwnerID != nil && *rec.ExamOwnerID == principal.UserID
	isAdmin := principal.Role == protocol.RoleAdmin
	if !isOwner && !isExamTeacher && !isAdmin {
		return nil, protocol.ErrNotFound // 他人无权访问统一返回 404，避免探测（UC-05、S04）
	}

	view := &SubmissionView{
		ID:                 strconv.FormatUint(rec.ID, 10),
		UserID:             strconv.FormatUint(rec.UserID, 10),
		ContextType:        rec.ContextType,
		ProblemVersionID:   strconv.FormatUint(rec.ProblemVersionID, 10),
		Language:           rec.Language,
		EnvironmentDigest:  rec.EnvironmentDigest,
		VersionContentHash: rec.VersionContentHash,
		Status:             rec.Status,
		Phase:              rec.ActivePhase,
		FinalVerdict:       rec.FinalVerdict,
		AcceptedAt:         rec.AcceptedAt,
		FinishedAt:         rec.FinishedAt,
		UpdatedAt:          rec.UpdatedAt,
	}

	// BR-11/BR-07: 本人或所属教师可看源码，管理员仅看审计字段或非越权字段
	if isOwner || isExamTeacher {
		view.SourceCode = rec.SourceCode
		view.CompileLog = rec.CompileLog
	}

	// BR-08 / BR-12: 考试中学生仅见阶段与最终判定，不返回逐点细节与隐藏测试点数量
	if rec.ContextType == protocol.ContextExam && isOwner && !isExamTeacher {
		return view, nil
	}

	// 练习提交仅保留公开样例，严格过滤隐藏测试点的 SampleOutputPreview（BR-08）
	filtered := make([]CaseResultView, 0, len(rec.Cases))
	for _, c := range rec.Cases {
		if !c.IsSample {
			c.SampleOutputPreview = nil
		}
		if rec.ContextType == protocol.ContextPractice && !c.IsSample && !isExamTeacher {
			// 练习模式不返回隐藏测试点输出预览，仅保留脱敏判定
			c.SampleOutputPreview = nil
		}
		filtered = append(filtered, c)
	}
	view.CaseResults = filtered
	return view, nil
}

// ListSubmissions 查询当前用户的提交历史或教师所属考试提交列表（对应 §6.1 GET /submissions）。
func (s *AuthorizedQueryService) ListSubmissions(ctx context.Context, principal *identity.AuthPrincipal, filter ListFilter) ([]SubmissionView, int64, error) {
	filter.ViewerUserID = principal.UserID
	filter.ViewerRole = principal.Role
	if filter.Page <= 0 {
		filter.Page = 1
	}
	if filter.Size <= 0 || filter.Size > 100 {
		filter.Size = 20
	}
	rows, total, err := s.repo.ListViews(ctx, filter)
	if err != nil {
		return nil, 0, err
	}
	out := make([]SubmissionView, 0, len(rows))
	for _, rec := range rows {
		out = append(out, SubmissionView{
			ID:                 strconv.FormatUint(rec.ID, 10),
			UserID:             strconv.FormatUint(rec.UserID, 10),
			ContextType:        rec.ContextType,
			ProblemVersionID:   strconv.FormatUint(rec.ProblemVersionID, 10),
			Language:           rec.Language,
			EnvironmentDigest:  rec.EnvironmentDigest,
			VersionContentHash: rec.VersionContentHash,
			Status:             rec.Status,
			FinalVerdict:       rec.FinalVerdict,
			AcceptedAt:         rec.AcceptedAt,
			FinishedAt:         rec.FinishedAt,
			UpdatedAt:          rec.UpdatedAt,
		})
	}
	return out, total, nil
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
	ticker := time.NewTicker(time.Second)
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
	leaseUntil := dbNow.Add(15 * time.Second)
	events, err := p.repo.ClaimPendingBatch(ctx, token, dbNow, leaseUntil, 20)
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
			nextAt := dbNow.Add(5 * time.Second)
			_ = p.repo.RescheduleOnError(ctx, ev.ID, token, nextAt)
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
