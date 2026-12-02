package submission

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

func TestSubmissionPolicy_Validate_BasisPaths(t *testing.T) {
	policy := SubmissionPolicy{}
	now := time.Date(2026, 11, 10, 12, 0, 10, 0, time.UTC)
	oldSubmit := now.Add(-5 * time.Second)
	recentSubmit := now.Add(-1 * time.Second)
	examID := uint64(10)

	validCode := "#include <iostream>\nint main(){return 0;}"
	validUTF8Exact65536 := strings.Repeat("a", 65536)
	oversizeUTF8 := strings.Repeat("中", 21846) // 21846 * 3 = 65538 bytes > 65536

	tests := []struct {
		name    string
		cmd     SubmitCommand
		ctx     SubmissionAuthContext
		wantErr error
	}{
		{
			name:    "BP-01a: empty source -> 422",
			cmd:     SubmitCommand{ProblemID: 1, Language: protocol.LangCPP17, SourceCode: "   "},
			ctx:     SubmissionAuthContext{HasProblemAccess: true, MaxGlobalPending: 200},
			wantErr: protocol.ErrValidation,
		},
		{
			name:    "BP-01b: exact 65536 bytes -> allowed",
			cmd:     SubmitCommand{ProblemID: 1, Language: protocol.LangCPP17, SourceCode: validUTF8Exact65536},
			ctx:     SubmissionAuthContext{HasProblemAccess: true, MaxGlobalPending: 200, LastSubmitAt: &oldSubmit},
			wantErr: nil,
		},
		{
			name:    "BP-01c: multi-byte UTF-8 > 65536 bytes -> 422",
			cmd:     SubmitCommand{ProblemID: 1, Language: protocol.LangCPP17, SourceCode: oversizeUTF8},
			ctx:     SubmissionAuthContext{HasProblemAccess: true, MaxGlobalPending: 200},
			wantErr: protocol.ErrValidation,
		},
		{
			name:    "BP-01d: unsupported language -> 422",
			cmd:     SubmitCommand{ProblemID: 1, Language: protocol.Language("RUST"), SourceCode: validCode},
			ctx:     SubmissionAuthContext{HasProblemAccess: true, MaxGlobalPending: 200},
			wantErr: protocol.ErrValidation,
		},
		{
			name:    "BP-04: no access -> 404",
			cmd:     SubmitCommand{ProblemID: 1, Language: protocol.LangCPP17, SourceCode: validCode},
			ctx:     SubmissionAuthContext{HasProblemAccess: false, MaxGlobalPending: 200},
			wantErr: protocol.ErrNotFound,
		},
		{
			name:    "BP-05a: not exam member -> 403",
			cmd:     SubmitCommand{ProblemID: 1, ExamID: &examID, Language: protocol.LangCPP17, SourceCode: validCode},
			ctx:     SubmissionAuthContext{HasProblemAccess: true, IsExamContext: true, IsExamMember: false, ExamWindowOpen: true},
			wantErr: protocol.ErrForbidden,
		},
		{
			name:    "BP-05b: exam window closed -> 409",
			cmd:     SubmitCommand{ProblemID: 1, ExamID: &examID, Language: protocol.LangCPP17, SourceCode: validCode},
			ctx:     SubmissionAuthContext{HasProblemAccess: true, IsExamContext: true, IsExamMember: true, ExamWindowOpen: false},
			wantErr: protocol.ErrExamNotActive,
		},
		{
			name: "BP-05c: exam disallowed language -> 422",
			cmd:  SubmitCommand{ProblemID: 1, ExamID: &examID, Language: protocol.LangPY3, SourceCode: "print(1)"},
			ctx: SubmissionAuthContext{
				HasProblemAccess: true,
				IsExamContext:    true,
				IsExamMember:     true,
				ExamWindowOpen:   true,
				AllowedLanguages: []protocol.Language{protocol.LangCPP17},
			},
			wantErr: protocol.ErrValidation,
		},
		{
			name:    "BP-06a: user quota >= 3 -> 429",
			cmd:     SubmitCommand{ProblemID: 1, Language: protocol.LangCPP17, SourceCode: validCode},
			ctx:     SubmissionAuthContext{HasProblemAccess: true, UserPendingCount: 3, MaxGlobalPending: 200},
			wantErr: protocol.ErrRateLimited,
		},
		{
			name:    "BP-06b: submit interval < 2s -> 429",
			cmd:     SubmitCommand{ProblemID: 1, Language: protocol.LangCPP17, SourceCode: validCode},
			ctx:     SubmissionAuthContext{HasProblemAccess: true, UserPendingCount: 0, LastSubmitAt: &recentSubmit, MaxGlobalPending: 200},
			wantErr: protocol.ErrRateLimited,
		},
		{
			name:    "BP-06c: global capacity reached -> 429",
			cmd:     SubmitCommand{ProblemID: 1, Language: protocol.LangCPP17, SourceCode: validCode},
			ctx:     SubmissionAuthContext{HasProblemAccess: true, GlobalPendingCount: 200, MaxGlobalPending: 200},
			wantErr: protocol.ErrCapacityExceeded,
		},
		{
			name:    "BP-07a: practice CPP17 allowed",
			cmd:     SubmitCommand{ProblemID: 1, Language: protocol.LangCPP17, SourceCode: validCode},
			ctx:     SubmissionAuthContext{HasProblemAccess: true, UserPendingCount: 1, GlobalPendingCount: 50, MaxGlobalPending: 200, LastSubmitAt: &oldSubmit},
			wantErr: nil,
		},
		{
			name:    "BP-07b: practice PY3 allowed",
			cmd:     SubmitCommand{ProblemID: 1, Language: protocol.LangPY3, SourceCode: "print(1+2)"},
			ctx:     SubmissionAuthContext{HasProblemAccess: true, UserPendingCount: 0, GlobalPendingCount: 10, MaxGlobalPending: 200, LastSubmitAt: &oldSubmit},
			wantErr: nil,
		},
		{
			name: "BP-08: exam allowed with whitelisted language",
			cmd:  SubmitCommand{ProblemID: 1, ExamID: &examID, Language: protocol.LangJAVA17, SourceCode: "public class Main{}"},
			ctx: SubmissionAuthContext{
				HasProblemAccess:   true,
				IsExamContext:      true,
				IsExamMember:       true,
				ExamWindowOpen:     true,
				AllowedLanguages:   []protocol.Language{protocol.LangCPP17, protocol.LangJAVA17},
				UserPendingCount:   0,
				GlobalPendingCount: 10,
				MaxGlobalPending:   200,
				LastSubmitAt:       &oldSubmit,
			},
			wantErr: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := policy.Validate(tc.cmd, tc.ctx, now)
			if tc.wantErr == nil && err != nil {
				t.Fatalf("expected nil, got %v", err)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("expected %v, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestComputeRequestHash_PreservesWhitespace(t *testing.T) {
	h1 := ComputeRequestHash(SubmitCommand{ProblemID: 1, Language: protocol.LangCPP17, SourceCode: "int main(){return 0;}"})
	h2 := ComputeRequestHash(SubmitCommand{ProblemID: 1, Language: protocol.LangCPP17, SourceCode: "int main(){ return 0; }"})
	if h1 == h2 {
		t.Fatal("expected different request hashes when whitespace differs")
	}
	h3 := ComputeRequestHash(SubmitCommand{ProblemID: 1, Language: protocol.LangCPP17, SourceCode: "int main(){return 0;}"})
	if h1 != h3 {
		t.Fatal("expected identical request hashes for identical payloads (BP-02)")
	}
}
