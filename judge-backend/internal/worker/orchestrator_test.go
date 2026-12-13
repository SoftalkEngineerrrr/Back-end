package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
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
	mu               sync.Mutex
	claimResp        *protocol.ClaimResponse
	claimErr         error
	artifacts        map[string]string // key: caseID + ":" + kind
	downloadErr      error
	downloadLog      []string
	phases           []protocol.JudgePhase
	finalReports     []protocol.ResultReportRequest
	infraReports     []protocol.InfraFailureRequest
	infraReportCtxOk []bool
	onDownload       func(caseID string, kind protocol.ArtifactKind)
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
	f.mu.Lock()
	f.downloadLog = append(f.downloadLog, caseID+":"+string(kind))
	cb := f.onDownload
	dlErr := f.downloadErr
	f.mu.Unlock()
	if cb != nil {
		cb(caseID, kind)
	}
	if dlErr != nil {
		return dlErr
	}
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

func (f *fakeJudgeClient) ReportInfraFailure(ctx context.Context, _ string, req protocol.InfraFailureRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.infraReports = append(f.infraReports, req)
	f.infraReportCtxOk = append(f.infraReportCtxOk, ctx.Err() == nil)
	return nil
}

type fakeSandbox struct {
	compileFn func(workDir string) (*CompileResult, error)
	runFn     func(callIdx int, workDir string) (*RunResult, error)
	runCtxFn  func(ctx context.Context, callIdx int, workDir string) (*RunResult, error)
	runCalls  int
}

func (s *fakeSandbox) Compile(_ context.Context, workDir string, _ protocol.Language, _, _ string) (*CompileResult, error) {
	if s.compileFn == nil {
		return &CompileResult{Succeeded: true, BinaryPath: filepath.Join(workDir, "main")}, nil
	}
	return s.compileFn(workDir)
}

func (s *fakeSandbox) Run(ctx context.Context, workDir, _, _ string, _ protocol.ExecutionLimits) (*RunResult, error) {
	s.runCalls++
	if s.runCtxFn != nil {
		return s.runCtxFn(ctx, s.runCalls, workDir)
	}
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

func TestJudgeOrchestrator_CompileBeforeDownload_And_NoDownloadOnCE(t *testing.T) {
	t.Run("compile before any download, expected downloaded only after run", func(t *testing.T) {
		claimResp, artifacts := newBaseClaimResponse()
		var events []string
		var mu sync.Mutex
		record := func(ev string) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		}

		client := &fakeJudgeClient{
			claimResp: claimResp,
			artifacts: artifacts,
			onDownload: func(caseID string, kind protocol.ArtifactKind) {
				record("download:" + caseID + ":" + string(kind))
			},
		}
		outputs := []string{"3\n", "30\n", "10\n"}
		sandbox := &fakeSandbox{
			compileFn: func(workDir string) (*CompileResult, error) {
				record("compile")
				return &CompileResult{Succeeded: true, BinaryPath: filepath.Join(workDir, "main")}, nil
			},
			runFn: func(callIdx int, workDir string) (*RunResult, error) {
				record("run:" + claimResp.TestCases[callIdx-1].TestCaseID)
				outPath, err := writeFakeStdout(workDir, outputs[callIdx-1])
				return &RunResult{OutputPath: outPath}, err
			},
		}

		orch := NewJudgeOrchestrator("w-test", client, sandbox, DefaultOutputChecker{}, discardLogger())
		if err := orch.Judge(context.Background(), protocol.OutboxMessage{AttemptID: "100"}); err != nil {
			t.Fatalf("Judge failed: %v", err)
		}

		want := []string{
			"compile",
			"download:1:input", "run:1", "download:1:expected",
			"download:2:input", "run:2", "download:2:expected",
			"download:3:input", "run:3", "download:3:expected",
		}
		if len(events) != len(want) {
			t.Fatalf("events = %v, want %v", events, want)
		}
		for i := range want {
			if events[i] != want[i] {
				t.Fatalf("event[%d] = %s, want %s (full=%v)", i, events[i], want[i], events)
			}
		}
	})

	t.Run("CE triggers zero artifact downloads", func(t *testing.T) {
		claimResp, artifacts := newBaseClaimResponse()
		client := &fakeJudgeClient{claimResp: claimResp, artifacts: artifacts}
		sandbox := &fakeSandbox{
			compileFn: func(_ string) (*CompileResult, error) {
				return &CompileResult{Succeeded: false, CompileLog: "syntax error"}, nil
			},
		}
		orch := NewJudgeOrchestrator("w-test", client, sandbox, DefaultOutputChecker{}, discardLogger())
		if err := orch.Judge(context.Background(), protocol.OutboxMessage{AttemptID: "100"}); err != nil {
			t.Fatalf("Judge failed: %v", err)
		}
		if len(client.downloadLog) != 0 {
			t.Fatalf("expected 0 artifact downloads on CE, got %v", client.downloadLog)
		}
	})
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

func TestJudgeOrchestrator_ClaimErrorClassification(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		wantErr bool
	}{
		{"404 terminal discard", &APIError{StatusCode: http.StatusNotFound}, false},
		{"409 already claimed discard", &APIError{StatusCode: http.StatusConflict}, false},
		{"503 transient retry", &APIError{StatusCode: http.StatusServiceUnavailable}, true},
		{"500 transient retry", &APIError{StatusCode: http.StatusInternalServerError}, true},
		{"network error transient retry", errors.New("connection refused"), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeJudgeClient{claimErr: tc.err}
			orch := NewJudgeOrchestrator("w-test", client, &fakeSandbox{}, DefaultOutputChecker{}, discardLogger())
			err := orch.Judge(context.Background(), protocol.OutboxMessage{AttemptID: "100"})
			if (err != nil) != tc.wantErr {
				t.Fatalf("Judge() err=%v, wantErr=%v", err, tc.wantErr)
			}
		})
	}
}

func TestJudgeOrchestrator_ParentCancel_ReportsInfraWithFreshCtx_NotTLE(t *testing.T) {
	claimResp, artifacts := newBaseClaimResponse()
	client := &fakeJudgeClient{claimResp: claimResp, artifacts: artifacts}

	parentCtx, parentCancel := context.WithCancel(context.Background())
	sandbox := &fakeSandbox{
		compileFn: func(workDir string) (*CompileResult, error) {
			return &CompileResult{Succeeded: true, BinaryPath: filepath.Join(workDir, "main")}, nil
		},
		runCtxFn: func(ctx context.Context, _ int, _ string) (*RunResult, error) {
			parentCancel()
			<-ctx.Done()
			// 即使底层误设 HitTLE=true，编排器在发现 ctx.Err()!=nil 后也必须上报 InfraFailure 而非 TLE。
			return &RunResult{HitTLE: true}, nil
		},
	}

	orch := NewJudgeOrchestrator("w-test", client, sandbox, DefaultOutputChecker{}, discardLogger())
	err := orch.Judge(parentCtx, protocol.OutboxMessage{AttemptID: "100"})
	if err == nil {
		t.Fatal("expected error when parentCtx canceled")
	}
	if len(client.finalReports) != 0 {
		t.Fatalf("must NEVER submit student verdict (TLE) on worker shutdown, got %+v", client.finalReports)
	}
	if len(client.infraReports) != 1 || client.infraReports[0].InfraErrorCode != "WORKER_CONTEXT_CANCELED" {
		t.Fatalf("expected WORKER_CONTEXT_CANCELED infra report, got %+v", client.infraReports)
	}
	if len(client.infraReportCtxOk) != 1 || !client.infraReportCtxOk[0] {
		t.Fatal("ReportInfraFailure must be called with a fresh non-canceled context")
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
		sandbox := &fakeSandbox{
			compileFn: func(workDir string) (*CompileResult, error) {
				return &CompileResult{Succeeded: true, BinaryPath: filepath.Join(workDir, "main")}, nil
			},
		}
		orch := NewJudgeOrchestrator("w-test", client, sandbox, DefaultOutputChecker{}, discardLogger())
		if err := orch.Judge(context.Background(), protocol.OutboxMessage{AttemptID: "100"}); err == nil {
			t.Fatal("expected error on artifact hash mismatch")
		}
		if len(client.infraReports) != 1 || client.infraReports[0].InfraErrorCode != "ARTIFACT_HASH_MISMATCH" {
			t.Errorf("expected ARTIFACT_HASH_MISMATCH infra report, got %+v", client.infraReports)
		}
	})

	t.Run("artifact download failure distinct from hash mismatch", func(t *testing.T) {
		claimResp, artifacts := newBaseClaimResponse()
		client := &fakeJudgeClient{
			claimResp:   claimResp,
			artifacts:   artifacts,
			downloadErr: errors.New("connection reset by peer"),
		}
		sandbox := &fakeSandbox{
			compileFn: func(workDir string) (*CompileResult, error) {
				return &CompileResult{Succeeded: true, BinaryPath: filepath.Join(workDir, "main")}, nil
			},
		}
		orch := NewJudgeOrchestrator("w-test", client, sandbox, DefaultOutputChecker{}, discardLogger())
		if err := orch.Judge(context.Background(), protocol.OutboxMessage{AttemptID: "100"}); err == nil {
			t.Fatal("expected error on artifact download failure")
		}
		if len(client.infraReports) != 1 || client.infraReports[0].InfraErrorCode != "ARTIFACT_DOWNLOAD_FAILED" {
			t.Errorf("expected ARTIFACT_DOWNLOAD_FAILED infra report, got %+v", client.infraReports)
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

	t.Run("zero test cases reports NO_TEST_CASES infra failure instead of AC", func(t *testing.T) {
		claimResp, artifacts := newBaseClaimResponse()
		claimResp.TestCases = nil
		client := &fakeJudgeClient{claimResp: claimResp, artifacts: artifacts}
		sandbox := &fakeSandbox{
			compileFn: func(workDir string) (*CompileResult, error) {
				return &CompileResult{Succeeded: true, BinaryPath: filepath.Join(workDir, "main")}, nil
			},
		}
		orch := NewJudgeOrchestrator("w-test", client, sandbox, DefaultOutputChecker{}, discardLogger())
		if err := orch.Judge(context.Background(), protocol.OutboxMessage{AttemptID: "100"}); err == nil {
			t.Fatal("expected error when claimed attempt has zero test cases")
		}
		if len(client.finalReports) != 0 {
			t.Fatalf("must not submit AC for zero test cases, got %+v", client.finalReports)
		}
		if len(client.infraReports) != 1 || client.infraReports[0].InfraErrorCode != "NO_TEST_CASES" {
			t.Fatalf("expected NO_TEST_CASES infra report, got %+v", client.infraReports)
		}
	})
}
