package exam

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jmoiron/sqlx"

	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/artifact"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/logging"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/mysql"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// ExamService 协调组卷、发布考试、名单锁定与考生进入考试（对应 UC-06、UC-07、R05、S03、S05）。
type ExamService struct {
	db                 *sqlx.DB
	repo               ExamRepository
	artifacts          artifact.Store
	audit              logging.AuditRepository
	trustedEnvDigest   string
	defaultAllowedLang string
}

// NewExamService 构造考试管理服务。
func NewExamService(db *sqlx.DB, repo ExamRepository, artifacts artifact.Store, audit logging.AuditRepository, trustedEnvDigest string) *ExamService {
	return &ExamService{
		db:                 db,
		repo:               repo,
		artifacts:          artifacts,
		audit:              audit,
		trustedEnvDigest:   trustedEnvDigest,
		defaultAllowedLang: protocol.DefaultAllowedLanguagesJSON(),
	}
}

func canManageExamOwner(actor *protocol.Principal, ownerID uint64) bool {
	if actor == nil {
		return false
	}
	return actor.Role == protocol.RoleAdmin || actor.UserID == ownerID
}

// ListPapers 返回教师本人的试卷分页列表（对应 GET /teacher/papers）。
func (s *ExamService) ListPapers(ctx context.Context, actor *protocol.Principal, page, size int) ([]PaperSummaryDTO, int64, error) {
	return s.repo.ListPapers(ctx, actor.UserID, actor.Role == protocol.RoleAdmin, page, size)
}

// GetPaperDetail 返回试卷详情及题项列表（对应 GET /teacher/papers/{id}）。
func (s *ExamService) GetPaperDetail(ctx context.Context, actor *protocol.Principal, paperID uint64) (*PaperDetailDTO, error) {
	p, err := s.repo.FindPaperByID(ctx, paperID)
	if err != nil {
		if errors.Is(err, protocol.ErrNotFound) {
			return nil, protocol.ErrNotFound
		}
		return nil, fmt.Errorf("find paper: %w", err)
	}
	if !canManageExamOwner(actor, p.OwnerID) {
		return nil, protocol.ErrNotFound
	}
	items, err := s.repo.ListPaperItemDetails(ctx, s.db, paperID)
	if err != nil {
		return nil, err
	}
	updatedAt := p.CreatedAt
	if p.SealedAt != nil {
		updatedAt = *p.SealedAt
	}
	return &PaperDetailDTO{
		PaperSummaryDTO: PaperSummaryDTO{
			ID:        strconv.FormatUint(p.ID, 10),
			Title:     p.Title,
			Status:    p.Status,
			Revision:  p.Revision,
			ItemCount: len(items),
			UpdatedAt: updatedAt.UTC(),
		},
		Items: items,
	}, nil
}

// CreatePaper 创建草稿试卷（对应 UC-06、§6.1 POST /teacher/papers）。
func (s *ExamService) CreatePaper(ctx context.Context, teacher *protocol.Principal, title string) (*Paper, error) {
	if strings.TrimSpace(title) == "" || len(title) > 200 {
		return nil, fmt.Errorf("%w: invalid paper title", protocol.ErrValidation)
	}
	p := &Paper{
		OwnerID: teacher.UserID,
		Title:   title,
		Status:  protocol.PaperDraft,
	}
	err := mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		id, err := s.repo.CreatePaper(ctx, tx, p)
		if err != nil {
			return err
		}
		p.ID = id
		return nil
	})
	return p, err
}

// UpdatePaperItems 整体替换草稿试卷题项，校验版本归属/可见性、序位唯一性、总分上限 <=10000 及乐观锁 revision（ISSUE-004/006）。
func (s *ExamService) UpdatePaperItems(ctx context.Context, teacher *protocol.Principal, paperID uint64, expectedRevision uint32, items []PaperItem) error {
	if len(items) == 0 || len(items) > protocol.MaxPaperItems {
		return fmt.Errorf("%w: paper items must be 1..%d", protocol.ErrValidation, protocol.MaxPaperItems)
	}
	seenOrdinal := make(map[uint16]struct{}, len(items))
	seenVersion := make(map[uint64]struct{}, len(items))
	versionIDs := make([]uint64, 0, len(items))
	var totalCents int64
	for _, it := range items {
		if it.Ordinal < 1 || it.Ordinal > protocol.MaxPaperItems {
			return fmt.Errorf("%w: ordinal must be 1..%d", protocol.ErrValidation, protocol.MaxPaperItems)
		}
		if _, dup := seenOrdinal[it.Ordinal]; dup {
			return fmt.Errorf("%w: duplicate paper item ordinal %d", protocol.ErrValidation, it.Ordinal)
		}
		seenOrdinal[it.Ordinal] = struct{}{}
		if it.ProblemVersionID == 0 {
			return fmt.Errorf("%w: invalid problemVersionId", protocol.ErrValidation)
		}
		if _, dup := seenVersion[it.ProblemVersionID]; dup {
			return fmt.Errorf("%w: duplicate problemVersionId %d", protocol.ErrValidation, it.ProblemVersionID)
		}
		seenVersion[it.ProblemVersionID] = struct{}{}
		versionIDs = append(versionIDs, it.ProblemVersionID)

		cents, err := parseStrictScoreCents(it.FullScore)
		if err != nil || cents <= 0 || cents > 100000 {
			return fmt.Errorf("%w: item fullScore must be in (0, 1000] with at most 2 decimals", protocol.ErrValidation)
		}
		totalCents += cents
	}
	if totalCents > protocol.MaxPaperTotalScoreCents {
		return fmt.Errorf("%w: paper total score cannot exceed 10000.00", protocol.ErrValidation)
	}
	return mysql.WithTx(ctx, s.db, func(tx *sqlx.Tx) error {
		p, err := s.repo.LockPaperByID(ctx, tx, paperID)
		if err != nil {
			if errors.Is(err, protocol.ErrNotFound) {
				return protocol.ErrNotFound
			}
			return fmt.Errorf("lock paper: %w", err)
		}
		if !canManageExamOwner(teacher, p.OwnerID) {
			return protocol.ErrNotFound
		}
		if p.Status != protocol.PaperDraft {
			return fmt.Errorf("%w: sealed paper cannot be modified", protocol.ErrConflict)
		}
		// ISSUE-004: 校验全部 problemVersionId 存在、题目 ACTIVE 且对当前教师合法可见（防跨教师私有题 IDOR）
		if err := s.repo.VerifyProblemVersionsAccessible(ctx, tx, teacher.UserID, teacher.Role == protocol.RoleAdmin, versionIDs); err != nil {
			return err
		}
		return s.repo.ReplacePaperItems(ctx, tx, paperID, expectedRevision, items)
	})
}
