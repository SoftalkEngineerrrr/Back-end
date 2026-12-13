package judge

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

const (
	defaultLeaseDuration = 30 * time.Second // 默认租约 30 秒（§4.8.3）
	maxAutoRetries       = 2                // P0 最多首轮 + 2 次自动重试（§4.8）
)

// ValidationFinishedCallback 在 VALIDATION 提交到达终态时通知题库服务更新版本状态（含 submissionID 防旧回调误伤，ISSUE-009）。
type ValidationFinishedCallback func(ctx context.Context, tx *sqlx.Tx, versionID, submissionID uint64, expectedContentHash string, verdict protocol.Verdict, dbNow time.Time) error

// JudgeCoordinator 处理 Worker 的领取、心跳、阶段上报、制品下载与结果回报（对应 R03、S02、D02）。
type JudgeCoordinator struct {
	db           *sqlx.DB
	repo         JudgeRepository
	artifacts    artifact.Store
	onValidation ValidationFinishedCallback
}

// NewJudgeCoordinator 构造评测协调服务。
func NewJudgeCoordinator(db *sqlx.DB, repo JudgeRepository, artifacts artifact.Store, onValidation ValidationFinishedCallback) *JudgeCoordinator {
	return &JudgeCoordinator{
		db:           db,
		repo:         repo,
		artifacts:    artifacts,
		onValidation: onValidation,
	}
}

// Claim 原子领取处于 CREATED 且为 active_attempt 的任务，签发随机 leaseToken（对应 S02、§4.8.3）。
func (c *JudgeCoordinator) Claim(ctx context.Context, attemptID uint64, workerID string) (*protocol.ClaimResponse, error) {
	rawBytes := make([]byte, 32)
	if _, err := rand.Read(rawBytes); err != nil {
		return nil, fmt.Errorf("generate lease token: %w", err)
	}
	rawToken := hex.EncodeToString(rawBytes)
	tokenHash := HashLeaseToken(rawToken)

	var claimed *ClaimedAttemptContext
	var leaseUntil time.Time
	err := mysql.WithTx(ctx, c.db, func(tx *sqlx.Tx) error {
		dbNow, err := mysql.NowUTC(ctx, tx)
		if err != nil {
			return err
		}
		leaseUntil = dbNow.Add(defaultLeaseDuration)
		claimed, err = c.repo.ClaimAttempt(ctx, tx, attemptID, workerID, tokenHash, dbNow, leaseUntil)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &protocol.ClaimResponse{
		AttemptID:          strconv.FormatUint(claimed.AttemptID, 10),
		SubmissionID:       strconv.FormatUint(claimed.SubmissionID, 10),
		LeaseToken:         rawToken,
		LeaseUntil:         leaseUntil,
		Language:           claimed.Language,
		SourceCode:         claimed.SourceCode,
		VersionContentHash: claimed.VersionContentHash,
		EnvironmentDigest:  claimed.EnvironmentDigest,
		CheckerType:        claimed.CheckerType,
		Limits:             claimed.Limits,
		TestCases:          claimed.TestCases,
	}, nil
}

// Heartbeat 校验活跃租约并续约到 dbNow + 30s（对应 S02、§4.8.3、§6.2）。
func (c *JudgeCoordinator) Heartbeat(ctx context.Context, attemptID uint64, rawToken string) (*protocol.HeartbeatResponse, error) {
	dbNow, err := mysql.NowUTC(ctx, c.db)
	if err != nil {
		return nil, err
	}
	newUntil := dbNow.Add(defaultLeaseDuration)
	ok, err := c.repo.ExtendLease(ctx, attemptID, HashLeaseToken(rawToken), dbNow, newUntil)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, protocol.ErrStaleLease
	}
	return &protocol.HeartbeatResponse{LeaseUntil: newUntil}, nil
}

// UpdatePhase 更新活跃租约的执行阶段 PREPARING/COMPILING/RUNNING/REPORTING（对应 §6.2）。
func (c *JudgeCoordinator) UpdatePhase(ctx context.Context, attemptID uint64, rawToken string, phase protocol.JudgePhase) error {
	if !protocol.IsValidJudgePhase(phase) {
		return fmt.Errorf("%w: invalid judge phase", protocol.ErrValidation)
	}
	dbNow, err := mysql.NowUTC(ctx, c.db)
	if err != nil {
		return err
	}
	ok, err := c.repo.UpdatePhase(ctx, attemptID, HashLeaseToken(rawToken), phase, dbNow)
	if err != nil {
		return err
	}
	if !ok {
		return protocol.ErrStaleLease
	}
	return nil
}

// OpenArtifact 校验有效租约与测试点归属后打开输入或期望输出只读流（对应 §6.2）。
func (c *JudgeCoordinator) OpenArtifact(ctx context.Context, attemptID, testCaseID uint64, kind protocol.ArtifactKind, rawToken string) (io.ReadCloser, error) {
	dbNow, err := mysql.NowUTC(ctx, c.db)
	if err != nil {
		return nil, err
	}
	meta, err := c.repo.AuthorizeAndGetArtifact(ctx, attemptID, testCaseID, kind, HashLeaseToken(rawToken), dbNow)
	if err != nil {
		return nil, err
	}
	return c.artifacts.Open(ctx, meta.ObjectKey)
}

// Complete 以 submission -> attempt 锁顺序执行 fencing 校验、结果合法性校验、幂等判定并写回结果（对应 S02、§4.8.3、ISSUE-010）。
func (c *JudgeCoordinator) Complete(ctx context.Context, attemptID uint64, req protocol.ResultReportRequest) (*protocol.ResultReportResponse, error) {
	if !protocol.IsValidReportVerdict(req.Verdict) {
		return nil, fmt.Errorf("%w: invalid report verdict %q", protocol.ErrValidation, req.Verdict)
	}
	tokenHash := HashLeaseToken(req.LeaseToken)
	var status string

	err := mysql.WithTx(ctx, c.db, func(tx *sqlx.Tx) error {
		dbNow, err := mysql.NowUTC(ctx, tx)
		if err != nil {
			return err
		}
		snap, err := c.repo.LockForReport(ctx, tx, attemptID)
		if err != nil {
			return err
		}
		// 终态已提交且 report_hash 相同直接返回 duplicate，不要求租约仍有效（§4.8.3）
		if snap.AttemptStatus == protocol.AttemptSucceeded && snap.ReportHash != nil {
			if *snap.ReportHash == req.ReportHash {
				status = "duplicate"
				return nil
			}
			return fmt.Errorf("%w: conflicting report hash for finalized attempt", protocol.ErrConflict)
		}
		// Fencing 校验：必须为 active attempt、LEASED 状态、token 匹配且租约未过期（§4.8.3）
		if !snap.IsActiveAttempt || snap.AttemptStatus != protocol.AttemptLeased ||
			snap.LeaseTokenHash == nil || *snap.LeaseTokenHash != tokenHash ||
			snap.LeaseUntil == nil || !snap.LeaseUntil.After(dbNow) {
			status = "stale"
			return nil
		}
		if err := c.repo.SaveCaseResultsAndFinish(ctx, tx, snap, req, dbNow); err != nil {
			return err
		}
		if snap.ContextType == protocol.ContextValidation && c.onValidation != nil {
			if err := c.onValidation(ctx, tx, snap.ProblemVersionID, snap.SubmissionID, snap.VersionContentHash, req.Verdict, dbNow); err != nil {
				return err
			}
		}
		status = "accepted"
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &protocol.ResultReportResponse{Status: status}, nil
}

// ReportInfraFailure 处理 Worker 上报的结构化基础设施故障，按预算退避重试或置为 SYSTEM_ERROR（对应 §4.8.4、§6.2）。
func (c *JudgeCoordinator) ReportInfraFailure(ctx context.Context, attemptID uint64, req protocol.InfraFailureRequest) error {
	tokenHash := HashLeaseToken(req.LeaseToken)
	return mysql.WithTx(ctx, c.db, func(tx *sqlx.Tx) error {
		dbNow, err := mysql.NowUTC(ctx, tx)
		if err != nil {
			return err
		}
		snap, err := c.repo.LockForReport(ctx, tx, attemptID)
		if err != nil {
			return err
		}
		if !snap.IsActiveAttempt || snap.AttemptStatus != protocol.AttemptLeased ||
			snap.LeaseTokenHash == nil || *snap.LeaseTokenHash != tokenHash ||
			snap.LeaseUntil == nil || !snap.LeaseUntil.After(dbNow) {
			return protocol.ErrStaleLease
		}
		exhausted, err := c.repo.MarkInfraFailedAndScheduleRetry(ctx, tx, snap, req.InfraErrorCode, dbNow, maxAutoRetries)
		if err != nil {
			return err
		}
		if exhausted && snap.ContextType == protocol.ContextValidation && c.onValidation != nil {
			return c.onValidation(ctx, tx, snap.ProblemVersionID, snap.SubmissionID, snap.VersionContentHash, protocol.VerdictSystemError, dbNow)
		}
		return nil
	})
}

// RecoveryService 负责租约过期扫描、重试唤醒、长期 CREATED 补发与管理员人工恢复（对应 UC-11、R03、A03、S06、D02）。
type RecoveryService struct {
	db           *sqlx.DB
	repo         JudgeRepository
	audit        logging.AuditRepository
	onValidation ValidationFinishedCallback
	logger       *slog.Logger
}

// NewRecoveryService 构造故障恢复服务。
func NewRecoveryService(db *sqlx.DB, repo JudgeRepository, audit logging.AuditRepository, onValidation ValidationFinishedCallback, logger *slog.Logger) *RecoveryService {
	return &RecoveryService{
		db:           db,
		repo:         repo,
		audit:        audit,
		onValidation: onValidation,
		logger:       logger,
	}
}

// Run 每 5 秒执行一次租约恢复与过期投递补发（对应 NFR-04、§4.8）。
func (s *RecoveryService) Run(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.RecoverExpiredAttempts(ctx); err != nil {
				s.logger.Error("recover expired attempts failed", "error", err)
			}
			if err := s.RepublishStaleQueuedAttempts(ctx); err != nil {
				s.logger.Error("republish stale queued attempts failed", "error", err)
			}
		}
	}
}

// RecoverExpiredAttempts 实现 A03：扫描超时 LEASED 尝试与到期 RETRY_WAIT 提交（对应 A03、D02）。
func (s *RecoveryService) RecoverExpiredAttempts(ctx context.Context) error {
	dbNow, err := mysql.NowUTC(ctx, s.db)
	if err != nil {
		return err
	}
	expiredIDs, err := s.repo.FindExpiredActiveCandidateIDs(ctx, dbNow, 50)
	if err != nil {
		return err
	}
	for _, attemptID := range expiredIDs {
		if err := mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
			now, err := mysql.NowUTC(ctx, tx)
			if err != nil {
				return err
			}
			snap, err := s.repo.LockForReport(ctx, tx, attemptID)
			if err != nil {
				return err
			}
			if !snap.IsActiveAttempt || snap.AttemptStatus != protocol.AttemptLeased ||
				snap.LeaseUntil == nil || snap.LeaseUntil.After(now) {
				return nil // 已被正常回报或续约，跳过（A03）
			}
			exhausted, err := s.repo.MarkInfraFailedAndScheduleRetry(ctx, tx, snap, "LEASE_EXPIRED", now, maxAutoRetries)
			if err != nil {
				return err
			}
			if exhausted && snap.ContextType == protocol.ContextValidation && s.onValidation != nil {
				return s.onValidation(ctx, tx, snap.ProblemVersionID, snap.SubmissionID, snap.VersionContentHash, protocol.VerdictSystemError, now)
			}
			return nil
		}); err != nil {
			s.logger.Warn("recover expired attempt failed", "attemptId", attemptID, "error", err)
		}
	}

	dueSubIDs, err := s.repo.FindDueRetrySubmissionIDs(ctx, dbNow, 50)
	if err != nil {
		return err
	}
	for _, subID := range dueSubIDs {
		if err := mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
			now, err := mysql.NowUTC(ctx, tx)
			if err != nil {
				return err
			}
			_, err = s.repo.CreateRetryAttemptAndOutbox(ctx, tx, subID, now)
			return err
		}); err != nil {
			s.logger.Warn("create retry attempt failed", "submissionId", subID, "error", err)
		}
	}
	return nil
}

// RepublishStaleQueuedAttempts 对 CREATED 超过 30 秒未领取的 active attempt 补发同 ID 通知（对应 §4.8.2、A03、D02）。
func (s *RecoveryService) RepublishStaleQueuedAttempts(ctx context.Context) error {
	dbNow, err := mysql.NowUTC(ctx, s.db)
	if err != nil {
		return err
	}
	threshold := dbNow.Add(-30 * time.Second)
	ids, err := s.repo.FindStaleCreatedAttemptIDs(ctx, threshold, 50)
	if err != nil {
		return err
	}
	for _, attemptID := range ids {
		if err := mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
			now, err := mysql.NowUTC(ctx, tx)
			if err != nil {
				return err
			}
			return s.repo.RepublishOutboxForAttempt(ctx, tx, attemptID, now)
		}); err != nil {
			s.logger.Warn("republish stale queued attempt failed", "attemptId", attemptID, "error", err)
		}
	}
	return nil
}

// AdminListTasks 返回管理员排查的提交与尝试列表（对应 UC-11、§6.1）。
func (s *RecoveryService) AdminListTasks(ctx context.Context, filter TaskFilter) ([]AdminTaskSummary, int64, error) {
	return s.repo.ListTasks(ctx, filter)
}

// AdminRecoverSubmission 管理员人工恢复 FAILED 提交（需原因与 UUID 幂等键、严格拒绝非 FAILED/VALIDATION/已 CLOSED 考试、受全局容量保护并写审计，ISSUE-008）。
func (s *RecoveryService) AdminRecoverSubmission(ctx context.Context, admin *protocol.Principal, submissionID uint64, idempotencyKey, reason string) (uint64, uint32, protocol.SubmissionStatus, bool, error) {
	trimmedReason := strings.TrimSpace(reason)
	if trimmedReason == "" {
		return 0, 0, "", false, fmt.Errorf("%w: recovery reason is required", protocol.ErrValidation)
	}
	parsedKey, err := uuid.Parse(strings.TrimSpace(idempotencyKey))
	if err != nil {
		return 0, 0, "", false, fmt.Errorf("%w: Idempotency-Key must be a valid UUID", protocol.ErrValidation)
	}
	normKey := parsedKey.String()

	var newAttemptID uint64
	var attemptNo uint32
	var currentStatus protocol.SubmissionStatus
	var alreadyRecovered bool
	err = mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		dbNow, err := mysql.NowUTC(ctx, tx)
		if err != nil {
			return err
		}
		newAttemptID, attemptNo, currentStatus, alreadyRecovered, err = s.repo.RecoverFailedSubmission(ctx, tx, submissionID, normKey, trimmedReason, dbNow)
		if err != nil {
			return err
		}
		if alreadyRecovered {
			return nil
		}
		return s.audit.Record(ctx, tx, logging.AuditEntry{
			ActorUserID: &admin.UserID,
			Action:      "SUBMISSION_RECOVERED",
			TargetType:  "submission",
			TargetID:    submissionID,
			Detail: map[string]any{
				"reason":         trimmedReason,
				"idempotencyKey": normKey,
				"newAttemptId":   newAttemptID,
				"attemptNo":      attemptNo,
			},
			RequestID: logging.RequestIDFromContext(ctx),
		})
	})
	return newAttemptID, attemptNo, currentStatus, alreadyRecovered, err
}
