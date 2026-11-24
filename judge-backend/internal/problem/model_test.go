package problem

import (
	"strings"
	"testing"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

func validDraftVersion() ProblemVersion {
	return ProblemVersion{
		ID:               101,
		ProblemID:        1,
		VersionNo:        1,
		StatementMD:      "给定两个整数 A 和 B，输出 A + B。",
		Difficulty:       protocol.DifficultyEasy,
		Status:           protocol.VersionDraft,
		Revision:         0,
		CheckerType:      protocol.CheckerTokens,
		TimeLimitMS:      1000,
		WallLimitMS:      3000,
		MemoryLimitKB:    262144,
		OutputLimitBytes: 1048576,
	}
}

func validTestCases() []TestCase {
	return []TestCase{
		{ID: 1, ProblemVersionID: 101, Ordinal: 1, IsSample: true, InputHash: "in-1", ExpectedHash: "exp-1"},
		{ID: 2, ProblemVersionID: 101, Ordinal: 2, IsSample: false, InputHash: "in-2", ExpectedHash: "exp-2"},
	}
}

func TestComputeContentHash_OrderAndFieldSensitivity(t *testing.T) {
	v := validDraftVersion()
	ordered := []TestCase{
		{Ordinal: 1, IsSample: true, InputHash: "in-1", ExpectedHash: "exp-1"},
		{Ordinal: 2, IsSample: false, InputHash: "in-2", ExpectedHash: "exp-2"},
	}
	shuffled := []TestCase{ordered[1], ordered[0]}

	h1 := ComputeContentHash(&v, ordered)
	h2 := ComputeContentHash(&v, shuffled)
	if h1 == "" || h1 != h2 {
		t.Fatalf("expected order-independent hash, got %q vs %q", h1, h2)
	}

	v2 := v
	v2.TimeLimitMS = 2000
	if ComputeContentHash(&v2, ordered) == h1 {
		t.Fatal("expected hash to change when TimeLimitMS changes")
	}
}

func TestValidateDraftForPublish(t *testing.T) {
	tests := []struct {
		name    string
		setup   func() (ProblemVersion, []TestCase)
		wantErr bool
	}{
		{
			name:    "valid draft",
			setup:   func() (ProblemVersion, []TestCase) { return validDraftVersion(), validTestCases() },
			wantErr: false,
		},
		{
			name: "non-DRAFT rejected",
			setup: func() (ProblemVersion, []TestCase) {
				v := validDraftVersion()
				v.Status = protocol.VersionReady
				return v, validTestCases()
			},
			wantErr: true,
		},
		{
			name: "empty statement rejected",
			setup: func() (ProblemVersion, []TestCase) {
				v := validDraftVersion()
				v.StatementMD = "   "
				return v, validTestCases()
			},
			wantErr: true,
		},
		{
			name: "oversize statement rejected",
			setup: func() (ProblemVersion, []TestCase) {
				v := validDraftVersion()
				v.StatementMD = strings.Repeat("a", 256*1024+1)
				return v, validTestCases()
			},
			wantErr: true,
		},
		{
			name: "missing hidden case rejected",
			setup: func() (ProblemVersion, []TestCase) {
				return validDraftVersion(), []TestCase{{Ordinal: 1, IsSample: true, InputHash: "a", ExpectedHash: "b"}}
			},
			wantErr: true,
		},
		{
			name: "missing sample case rejected",
			setup: func() (ProblemVersion, []TestCase) {
				return validDraftVersion(), []TestCase{{Ordinal: 1, IsSample: false, InputHash: "a", ExpectedHash: "b"}}
			},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v, cases := tc.setup()
			err := ValidateDraftForPublish(&v, cases)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateDraftForPublish() err = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}
