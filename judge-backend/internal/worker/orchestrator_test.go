package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

type fakeJudgeClient struct {
	mu           sync.Mutex
	claimResp    *protocol.ClaimResponse
	claimErr     error
	artifacts    map[string]string // key: caseID + ":" + kind
	phases       []protocol.JudgePhase
	finalReports []protocol.ResultReportRequest
	infraReports []protocol.InfraFailureRequest
}

func (f *fakeJudgeClient) Claim(_ context.Context, _, _ string) (*protocol.ClaimResponse, error) {
	if f.claimErr != nil {
		return nil, f.claimErr
	}
	return f.claimResp, nil
}

func (f *fakeJudgeClient) Heartbeat(_ context.Context, _, _ string) (*protocol.HeartbeatResponse, error) {
	return &protocol.HeartbeatResponse{LeaseUntil: time.Now().Add(30 * time.Second)}, nil
}

func (f *fakeJudgeClient) UpdatePhase(_ context.Context, _, _ string, phase protocol.JudgePhase) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.phases = append(f.phases, phase)
	return nil
}

func (f *fakeJudgeClient) DownloadArtifact(_ context.Context, _, caseID string, kind protocol.ArtifactKind, _ string, dst io.Writer) error {
	content, ok := f.artifacts[caseID+":"+string(kind)]
	if !ok {
		return errors.New("artifact not found")
	}
	_, err := io.WriteString(dst, content)
	return err
}

func (f *fakeJudgeClient) ReportResult(_ context.Context, _ string, req protocol.ResultReportRequest) (*protocol.ResultReportResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.finalReports = append(f.finalReports, req)
	return &protocol.ResultReportResponse{Status: "accepted"}, nil
}

func (f *fakeJudgeClient) ReportInfraFailure(_ context.Context, _ string, req protocol.InfraFailureRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.infraReports = append(f.infraReports, req)
	return nil
}

type fakeSandbox struct {
	compileFn func(workDir string) (*CompileResult, error)
	runFn     func(callIdx int, workDir string) (*RunResult, error)
	runCalls  int
}

func (s *fakeSandbox) Compile(_ context.Context, workDir string, _ protocol.Language, _, _ string) (*CompileResult, error) {
	return s.compileFn(workDir)
}

func (s *fakeSandbox) Run(_ context.Context, workDir, _, _ string, _ protocol.ExecutionLimits) (*RunResult, error) {
	s.runCalls++
	return s.runFn(s.runCalls, workDir)
}

func (s *fakeSandbox) Terminate(_ context.Context, _ string) error {
	return nil
}

func newBaseClaimResponse() (*protocol.ClaimResponse, map[string]string) {
	artifacts := map[string]string{
		"1:input":    "1 2\n",
		"1:expected": "3\n",
		"2:input":    "10 20\n",
		"2:expected": "30\n",
		"3:input":    "5 5\n",
		"3:expected": "10\n",
	}
	resp := &protocol.ClaimResponse{
		AttemptID:   "100",
		LeaseToken:  "lease-tok",
		Language:    protocol.LangCPP17,
		SourceCode:  "int main(){}",
		CheckerType: protocol.CheckerTokens,
		Limits:      protocol.ExecutionLimits{TimeLimitMS: 1000, WallLimitMS: 3000, MemoryLimitKB: 262144, OutputLimitBytes: 1048576},
		TestCases: []protocol.TestCaseMeta{
			{TestCaseID: "1", Ordinal: 1, IsSample: true, InputHash: sha256Hex(artifacts["1:input"]), ExpectedHash: sha256Hex(artifacts["1:expected"])},
			{TestCaseID: "2", Ordinal: 2, IsSample: false, InputHash: sha256Hex(artifacts["2:input"]), ExpectedHash: sha256Hex(artifacts["2:expected"])},
			{TestCaseID: "3", Ordinal: 3, IsSample: false, InputHash: sha256Hex(artifacts["3:input"]), ExpectedHash: sha256Hex(artifacts["3:expected"])},
		},
	}
	return resp, artifacts
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func writeFakeStdout(workDir, content string) (string, error) {
	outPath := filepath.Join(workDir, "stdout.out")
	return outPath, os.WriteFile(outPath, []byte(content), 0o600)
}

func TestJudgeOrchestrator_AC(t *testing.T) {
	claimResp, artifacts := newBaseClaimResponse()
	client := &fakeJudgeClient{claimResp: claimResp, artifacts: artifacts}
	outputs := []string{"3\n", "30\n", "10\n"}
	sandbox := &fakeSandbox{
		compileFn: func(workDir string) (*CompileResult, error) {
			return &CompileResult{Succeeded: true, BinaryPath: filepath.Join(workDir, "main")}, nil
		},
		runFn: func(callIdx int, workDir string) (*RunResult, error) {
			outPath, err := writeFakeStdout(workDir, outputs[callIdx-1])
			if err != nil {
				return nil, err
			}
			return &RunResult{OutputPath: outPath, CPUMS: 5, WallMS: 10, MemoryKB: 1024}, nil
		},
	}

	orch := NewJudgeOrchestrator("w-test", client, sandbox, DefaultOutputChecker{}, discardLogger())
	if err := orch.Judge(context.Background(), protocol.OutboxMessage{AttemptID: "100"}); err != nil {
		t.Fatalf("Judge returned unexpected error: %v", err)
	}
	if len(client.finalReports) != 1 {
		t.Fatalf("finalReports = %d, want 1", len(client.finalReports))
	}
	rep := client.finalReports[0]
	if rep.Verdict != protocol.VerdictAC {
		t.Errorf("verdict = %s, want AC", rep.Verdict)
	}
	if len(rep.CaseResults) != 3 {
		t.Fatalf("case results = %d, want 3", len(rep.CaseResults))
	}
	if rep.CaseResults[0].SampleOutputPreview == nil || *rep.CaseResults[0].SampleOutputPreview != "3\n" {
		t.Errorf("expected sample preview for case 1, got %v", rep.CaseResults[0].SampleOutputPreview)
	}
	if rep.CaseResults[1].SampleOutputPreview != nil {
		t.Errorf("expected nil preview for hidden case 2, got %v", *rep.CaseResults[1].SampleOutputPreview)
	}
	if len(client.infraReports) != 0 {
		t.Errorf("unexpected infra reports: %+v", client.infraReports)
	}
}

func TestJudgeOrchestrator_FirstFailureVerdict(t *testing.T) {
	claimResp, artifacts := newBaseClaimResponse()
	client := &fakeJudgeClient{claimResp: claimResp, artifacts: artifacts}
	sandbox := &fakeSandbox{
		compileFn: func(workDir string) (*CompileResult, error) {
			return &CompileResult{Succeeded: true, BinaryPath: filepath.Join(workDir, "main")}, nil
		},
		runFn: func(callIdx int, workDir string) (*RunResult, error) {
			if callIdx == 1 {
				outPath, err := writeFakeStdout(workDir, "3\n")
				return &RunResult{OutputPath: outPath}, err
			}
			// 第二个测试点返回错误答案，第三个测试点必须不再执行（Fail-Fast）
			outPath, err := writeFakeStdout(workDir, "999\n")
			return &RunResult{OutputPath: outPath}, err
		},
	}

	orch := NewJudgeOrchestrator("w-test", client, sandbox, DefaultOutputChecker{}, discardLogger())
	if err := orch.Judge(context.Background(), protocol.OutboxMessage{AttemptID: "100"}); err != nil {
		t.Fatalf("Judge returned unexpected error: %v", err)
	}
	if sandbox.runCalls != 2 {
		t.Errorf("sandbox.runCalls = %d, want 2 (fail-fast after WA)", sandbox.runCalls)
	}
	if len(client.finalReports) != 1 || client.finalReports[0].Verdict != protocol.VerdictWA {
		t.Fatalf("expected single WA report, got %+v", client.finalReports)
	}
	if len(client.finalReports[0].CaseResults) != 2 {
		t.Errorf("case results = %d, want 2", len(client.finalReports[0].CaseResults))
	}
}

func TestJudgeOrchestrator_CompileError(t *testing.T) {
	claimResp, artifacts := newBaseClaimResponse()
	client := &fakeJudgeClient{claimResp: claimResp, artifacts: artifacts}
	sandbox := &fakeSandbox{
		compileFn: func(_ string) (*CompileResult, error) {
			return &CompileResult{Succeeded: false, CompileLog: "main.cpp:1: error: expected ';'"}, nil
		},
		runFn: func(_ int, _ string) (*RunResult, error) {
			t.Fatal("Run must not be called when Compile fails")
			return nil, nil
		},
	}

	orch := NewJudgeOrchestrator("w-test", client, sandbox, DefaultOutputChecker{}, discardLogger())
	if err := orch.Judge(context.Background(), protocol.OutboxMessage{AttemptID: "100"}); err != nil {
		t.Fatalf("Judge returned unexpected error: %v", err)
	}
	if len(client.finalReports) != 1 {
		t.Fatalf("finalReports = %d, want 1", len(client.finalReports))
	}
	rep := client.finalReports[0]
	if rep.Verdict != protocol.VerdictCE {
		t.Errorf("verdict = %s, want CE", rep.Verdict)
	}
	if rep.CompileLog == nil || *rep.CompileLog == "" {
		t.Error("expected non-empty compile log")
	}
	if len(rep.CaseResults) != 0 {
		t.Errorf("expected 0 case results on CE, got %d", len(rep.CaseResults))
	}
}

func TestJudgeOrchestrator_InfraFailure(t *testing.T) {
	t.Run("compile infra failure", func(t *testing.T) {
		claimResp, artifacts := newBaseClaimResponse()
		client := &fakeJudgeClient{claimResp: claimResp, artifacts: artifacts}
		sandbox := &fakeSandbox{
			compileFn: func(_ string) (*CompileResult, error) {
				return &CompileResult{InfraFailure: true, InfraCode: "COMPILER_UNAVAILABLE"}, errors.New("g++ not found")
			},
		}
		orch := NewJudgeOrchestrator("w-test", client, sandbox, DefaultOutputChecker{}, discardLogger())
		if err := orch.Judge(context.Background(), protocol.OutboxMessage{AttemptID: "100"}); err == nil {
			t.Fatal("expected error on compile infra failure")
		}
		if len(client.finalReports) != 0 {
			t.Errorf("expected no final verdict report, got %+v", client.finalReports)
		}
		if len(client.infraReports) != 1 || client.infraReports[0].InfraErrorCode != "COMPILER_UNAVAILABLE" {
			t.Errorf("expected COMPILER_UNAVAILABLE infra report, got %+v", client.infraReports)
		}
	})

	t.Run("artifact hash mismatch", func(t *testing.T) {
		claimResp, artifacts := newBaseClaimResponse()
		artifacts["1:input"] = "corrupted-payload"
		client := &fakeJudgeClient{claimResp: claimResp, artifacts: artifacts}
		sandbox := &fakeSandbox{}
		orch := NewJudgeOrchestrator("w-test", client, sandbox, DefaultOutputChecker{}, discardLogger())
		if err := orch.Judge(context.Background(), protocol.OutboxMessage{AttemptID: "100"}); err == nil {
			t.Fatal("expected error on artifact hash mismatch")
		}
		if len(client.infraReports) != 1 || client.infraReports[0].InfraErrorCode != "ARTIFACT_HASH_MISMATCH" {
			t.Errorf("expected ARTIFACT_HASH_MISMATCH infra report, got %+v", client.infraReports)
		}
	})

	t.Run("sandbox run infra failure", func(t *testing.T) {
		claimResp, artifacts := newBaseClaimResponse()
		client := &fakeJudgeClient{claimResp: claimResp, artifacts: artifacts}
		sandbox := &fakeSandbox{
			compileFn: func(workDir string) (*CompileResult, error) {
				return &CompileResult{Succeeded: true, BinaryPath: filepath.Join(workDir, "main")}, nil
			},
			runFn: func(_ int, _ string) (*RunResult, error) {
				return &RunResult{InfraFailure: true, InfraCode: "ISOLATE_INIT_FAILED"}, errors.New("cgroup error")
			},
		}
		orch := NewJudgeOrchestrator("w-test", client, sandbox, DefaultOutputChecker{}, discardLogger())
		if err := orch.Judge(context.Background(), protocol.OutboxMessage{AttemptID: "100"}); err == nil {
			t.Fatal("expected error on run infra failure")
		}
		if len(client.finalReports) != 0 {
			t.Errorf("expected no final verdict report, got %+v", client.finalReports)
		}
		if len(client.infraReports) != 1 || client.infraReports[0].InfraErrorCode != "ISOLATE_INIT_FAILED" {
			t.Errorf("expected ISOLATE_INIT_FAILED infra report, got %+v", client.infraReports)
		}
	})
}
