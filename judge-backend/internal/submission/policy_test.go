package submission

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

func TestSubmissionPolicy_Validate_BasisPaths(t *testing.T) {
	now := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	last := now.Add(-10 * time.Second)
	examID := uint64(3001)
	validCode := "int main(){return 0;}"
	policy := SubmissionPolicy{}

	basePractice := SubmissionAuthContext{
		HasProblemAccess:   true,
		UserPendingCount:   0,
		GlobalPendingCount: 10,
		MaxGlobalPending:   200,
		LastSubmitAt:       &last,
	}
	baseExam := SubmissionAuthContext{
		HasProblemAccess:   true,
		IsExamContext:      true,
		IsExamMember:       true,
		ExamWindowOpen:     true,
		UserPendingCount:   0,
		GlobalPendingCount: 10,
		MaxGlobalPending:   200,
		LastSubmitAt:       &last,
	}

	tests := []struct {
		name    string
		cmd     SubmitCommand
		ctx     SubmissionAuthContext
		wantErr error
	}{
		{
			name:    "BP-01: empty source -> 422",
			cmd:     SubmitCommand{ProblemID: 1, Language: protocol.LangCPP17, SourceCode: "  \n"},
			ctx:     basePractice,
			wantErr: protocol.ErrValidation,
		},
		{
			name:    "BP-01b: oversize source -> 422",
			cmd:     SubmitCommand{ProblemID: 1, Language: protocol.LangCPP17, SourceCode: strings.Repeat("a", 65537)},
			ctx:     basePractice,
			wantErr: protocol.ErrValidation,
		},
		{
			name:    "BP-04: no access -> 404",
			cmd:     SubmitCommand{ProblemID: 1, Language: protocol.LangCPP17, SourceCode: validCode},
			ctx:     SubmissionAuthContext{HasProblemAccess: false},
			wantErr: protocol.ErrNotFound,
		},
		{
			name: "BP-05a: not exam member -> 403",
			cmd:  SubmitCommand{ProblemID: 1, ExamID: &examID, Language: protocol.LangCPP17, SourceCode: validCode},
			ctx: func() SubmissionAuthContext {
				c := baseExam
				c.IsExamMember = false
				return c
			}(),
			wantErr: protocol.ErrForbidden,
		},
		{
			name: "BP-05b: exam window closed -> 409",
			cmd:  SubmitCommand{ProblemID: 1, ExamID: &examID, Language: protocol.LangCPP17, SourceCode: validCode},
			ctx: func() SubmissionAuthContext {
				c := baseExam
				c.ExamWindowOpen = false
				return c
			}(),
			wantErr: protocol.ErrExamNotActive,
		},
		{
			name: "BP-06a: user quota >= 3 -> 429",
			cmd:  SubmitCommand{ProblemID: 1, Language: protocol.LangCPP17, SourceCode: validCode},
			ctx: func() SubmissionAuthContext {
				c := basePractice
				c.UserPendingCount = 3
				return c
			}(),
			wantErr: protocol.ErrRateLimited,
		},
		{
			name: "BP-06b: global capacity reached -> 429",
			cmd:  SubmitCommand{ProblemID: 1, Language: protocol.LangCPP17, SourceCode: validCode},
			ctx: func() SubmissionAuthContext {
				c := basePractice
				c.GlobalPendingCount = 200
				return c
			}(),
			wantErr: protocol.ErrCapacityExceeded,
		},
		{
			name:    "BP-07: practice allowed",
			cmd:     SubmitCommand{ProblemID: 1, Language: protocol.LangCPP17, SourceCode: validCode},
			ctx:     basePractice,
			wantErr: nil,
		},
		{
			name:    "BP-08: exam allowed",
			cmd:     SubmitCommand{ProblemID: 1, ExamID: &examID, Language: protocol.LangCPP17, SourceCode: validCode},
			ctx:     baseExam,
			wantErr: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := policy.Validate(tc.cmd, tc.ctx, now)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("expected nil, got %v", err)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("expected %v, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestComputeRequestHash_PreservesWhitespace(t *testing.T) {
	c1 := SubmitCommand{ProblemID: 1, Language: protocol.LangCPP17, SourceCode: "int main(){return 0;}"}
	c2 := SubmitCommand{ProblemID: 1, Language: protocol.LangCPP17, SourceCode: "int main(){return 0;}\n"}
	if ComputeRequestHash(c1) == ComputeRequestHash(c2) {
		t.Fatal("expected ComputeRequestHash to preserve trailing newline")
	}
}
