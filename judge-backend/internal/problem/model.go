package problem

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// Problem 对应领域模型 Problem 与数据表 problem（§3.6、§5.3.3）。
type Problem struct {
	ID               uint64                     `db:"id"`
	Title            string                     `db:"title"`
	OwnerID          uint64                     `db:"owner_id"`
	Visibility       protocol.ProblemVisibility `db:"visibility"`
	Status           protocol.ProblemStatus     `db:"status"`
	CurrentVersionID *uint64                    `db:"current_version_id"`
	CreatedAt        time.Time                  `db:"created_at"`
}

// ProblemVersion 对应领域模型 ProblemVersion 与数据表 problem_version（§3.6、§5.3.4）。
type ProblemVersion struct {
	ID                     uint64                 `db:"id"`
	ProblemID              uint64                 `db:"problem_id"`
	VersionNo              uint32                 `db:"version_no"`
	StatementMD            string                 `db:"statement_md"`
	Difficulty             protocol.Difficulty    `db:"difficulty"`
	Status                 protocol.VersionStatus `db:"status"`
	Revision               uint32                 `db:"revision"`
	CheckerType            protocol.CheckerType   `db:"checker_type"`
	TimeLimitMS            uint32                 `db:"time_limit_ms"`
	WallLimitMS            uint32                 `db:"wall_limit_ms"`
	MemoryLimitKB          uint32                 `db:"memory_limit_kb"`
	OutputLimitBytes       uint32                 `db:"output_limit_bytes"`
	ContentHash            *string                `db:"content_hash"`
	ValidationSubmissionID *uint64                `db:"validation_submission_id"`
	CreatedAt              time.Time              `db:"created_at"`
	ReadyAt                *time.Time             `db:"ready_at"`
}

// TestCase 对应领域模型 TestCase 与数据表 test_case（§3.6、§5.3.5）。
type TestCase struct {
	ID               uint64 `db:"id"`
	ProblemVersionID uint64 `db:"problem_version_id"`
	Ordinal          uint16 `db:"ordinal"`
	IsSample         bool   `db:"is_sample"`
	InputKey         string `db:"input_key"`
	ExpectedKey      string `db:"expected_key"`
	InputHash        string `db:"input_hash"`
	ExpectedHash     string `db:"expected_hash"`
	InputBytes       uint32 `db:"input_bytes"`
	ExpectedBytes    uint32 `db:"expected_bytes"`
}

// ComputeContentHash 计算版本不可变内容摘要，覆盖题面、测试点哈希、限制与 checker（对应 §5.3.4）。
func ComputeContentHash(v *ProblemVersion, cases []TestCase) string {
	sorted := make([]TestCase, len(cases))
	copy(sorted, cases)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Ordinal < sorted[j].Ordinal })

	var b strings.Builder
	fmt.Fprintf(&b, "stmt:%s|checker:%s|tl:%d|wl:%d|ml:%d|ol:%d|",
		v.StatementMD, v.CheckerType, v.TimeLimitMS, v.WallLimitMS, v.MemoryLimitKB, v.OutputLimitBytes)
	for _, tc := range sorted {
		fmt.Fprintf(&b, "%d:%t:%s:%s|", tc.Ordinal, tc.IsSample, tc.InputHash, tc.ExpectedHash)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// ValidateDraftForPublish 校验草稿版本是否满足发布校验的前置条件（对应 UC-02、§5.3.4-5.3.5）。
func ValidateDraftForPublish(v *ProblemVersion, cases []TestCase) error {
	if v.Status != protocol.VersionDraft {
		return fmt.Errorf("%w: only DRAFT version can be validated", protocol.ErrConflict)
	}
	if strings.TrimSpace(v.StatementMD) == "" || len(v.StatementMD) > 256*1024 {
		return fmt.Errorf("%w: statement_md must be 1..262144 bytes", protocol.ErrValidation)
	}
	if v.TimeLimitMS < 100 || v.TimeLimitMS > 3000 || v.WallLimitMS < v.TimeLimitMS || v.WallLimitMS > 5000 {
		return fmt.Errorf("%w: invalid time/wall limits", protocol.ErrValidation)
	}
	if v.MemoryLimitKB < 65536 || v.MemoryLimitKB > 262144 || v.OutputLimitBytes < 1024 || v.OutputLimitBytes > 1048576 {
		return fmt.Errorf("%w: invalid memory/output limits", protocol.ErrValidation)
	}
	if len(cases) == 0 || len(cases) > 10 {
		return fmt.Errorf("%w: test case count must be 1..10", protocol.ErrValidation)
	}
	var hasSample, hasHidden bool
	for _, tc := range cases {
		if tc.IsSample {
			hasSample = true
		} else {
			hasHidden = true
		}
	}
	if !hasSample || !hasHidden {
		return fmt.Errorf("%w: require at least 1 sample and 1 hidden test case", protocol.ErrValidation)
	}
	return nil
}
