package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

const (
	attemptWatchdogTimeout = 90 * time.Second // 单次尝试总 wall watchdog 为 90 秒（§4.8.5）
	heartbeatInterval      = 5 * time.Second  // 租约续期心跳周期（§4.2、S02）
	samplePreviewMaxBytes  = 4096             // 公开样例输出预览截断上限（字节）
)

// JudgeOrchestrator 编排单次评测的领取、心跳、数据校验、隔离编译、逐点运行与结果回报（对应 A02、S02、D02）。
type JudgeOrchestrator struct {
	workerID string
	client   JudgeClient
	sandbox  SandboxAdapter
	checker  OutputChecker
	logger   *slog.Logger
}

// NewJudgeOrchestrator 构造评测编排器。
func NewJudgeOrchestrator(workerID string, client JudgeClient, sandbox SandboxAdapter, checker OutputChecker, logger *slog.Logger) *JudgeOrchestrator {
	return &JudgeOrchestrator{
		workerID: workerID,
		client:   client,
		sandbox:  sandbox,
		checker:  checker,
		logger:   logger,
	}
}

// Judge 执行 A02 完整流程：领取 -> 心跳续约 -> 下载校验 -> 编译 -> 逐点运行与比对 -> 回报 -> defer 清理临时目录。
func (o *JudgeOrchestrator) Judge(parentCtx context.Context, task protocol.OutboxMessage) error {
	ctx, cancel := context.WithTimeout(parentCtx, attemptWatchdogTimeout)
	defer cancel()

	claimed, err := o.client.Claim(ctx, task.AttemptID, o.workerID)
	if err != nil {
		// 已被领取或已终态直接丢弃重复通知（S02）
		o.logger.Info("claim attempt skipped or failed", "attemptId", task.AttemptID, "error", err)
		return nil
	}

	workDir, err := os.MkdirTemp("", "judge-"+claimed.AttemptID+"-*")
	if err != nil {
		o.reportInfra(ctx, claimed, protocol.PhasePreparing, "WORKDIR_CREATE_FAILED", err.Error())
		return err
	}
	defer func() {
		if rmErr := os.RemoveAll(workDir); rmErr != nil {
			o.logger.Warn("cleanup workDir failed", "workDir", workDir, "error", rmErr)
		}
	}()

	hbDone := o.startHeartbeat(ctx, cancel, claimed)
	defer func() {
		cancel()
		<-hbDone
	}()

	caseDir := filepath.Join(workDir, "cases")
	if err := o.prepareCases(ctx, claimed, caseDir); err != nil {
		return err
	}

	compRes, err := o.compileSubmission(ctx, claimed, workDir)
	if err != nil {
		return err
	}
	if !compRes.Succeeded {
		return o.submitFinalReport(ctx, claimed, protocol.VerdictCE, &compRes.CompileLog, nil)
	}

	finalVerdict, results, err := o.executeTestCases(ctx, claimed, workDir, caseDir, compRes.BinaryPath)
	if err != nil {
		return err
	}

	o.updatePhaseBestEffort(ctx, claimed, protocol.PhaseReporting)
	return o.submitFinalReport(ctx, claimed, finalVerdict, &compRes.CompileLog, results)
}

func (o *JudgeOrchestrator) startHeartbeat(ctx context.Context, cancel context.CancelFunc, claimed *protocol.ClaimResponse) <-chan struct{} {
	hbDone := make(chan struct{})
	go func() {
		defer close(hbDone)
		ticker := time.NewTicker(heartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, err := o.client.Heartbeat(ctx, claimed.AttemptID, claimed.LeaseToken); err != nil {
					o.logger.Warn("heartbeat failed, cancelling attempt execution", "attemptId", claimed.AttemptID, "error", err)
					cancel()
					return
				}
			}
		}
	}()
	return hbDone
}

func (o *JudgeOrchestrator) prepareCases(ctx context.Context, claimed *protocol.ClaimResponse, caseDir string) error {
	if err := os.MkdirAll(caseDir, 0o700); err != nil {
		o.reportInfra(ctx, claimed, protocol.PhasePreparing, "CASEDIR_CREATE_FAILED", err.Error())
		return err
	}
	for _, tc := range claimed.TestCases {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		inPath := filepath.Join(caseDir, tc.TestCaseID+".in")
		expPath := filepath.Join(caseDir, tc.TestCaseID+".out")
		if err := o.downloadAndVerify(ctx, claimed.AttemptID, tc.TestCaseID, protocol.ArtifactInput, claimed.LeaseToken, inPath, tc.InputHash); err != nil {
			o.reportInfra(ctx, claimed, protocol.PhasePreparing, "ARTIFACT_HASH_MISMATCH", err.Error())
			return err
		}
		if err := o.downloadAndVerify(ctx, claimed.AttemptID, tc.TestCaseID, protocol.ArtifactExpected, claimed.LeaseToken, expPath, tc.ExpectedHash); err != nil {
			o.reportInfra(ctx, claimed, protocol.PhasePreparing, "ARTIFACT_HASH_MISMATCH", err.Error())
			return err
		}
	}
	return nil
}

func (o *JudgeOrchestrator) compileSubmission(ctx context.Context, claimed *protocol.ClaimResponse, workDir string) (*CompileResult, error) {
	o.updatePhaseBestEffort(ctx, claimed, protocol.PhaseCompiling)
	compileDir := filepath.Join(workDir, "compile")
	if err := os.MkdirAll(compileDir, 0o700); err != nil {
		o.reportInfra(ctx, claimed, protocol.PhaseCompiling, "COMPILE_DIR_CREATE_FAILED", err.Error())
		return nil, err
	}
	compRes, err := o.sandbox.Compile(ctx, compileDir, claimed.Language, claimed.SourceCode, claimed.EnvironmentDigest)
	if err != nil || (compRes != nil && compRes.InfraFailure) {
		code := "COMPILE_INFRA_ERROR"
		if compRes != nil && compRes.InfraCode != "" {
			code = compRes.InfraCode
		}
		if err == nil {
			err = errors.New(code)
		}
		o.reportInfra(ctx, claimed, protocol.PhaseCompiling, code, err.Error())
		return nil, err
	}
	return compRes, nil
}

func (o *JudgeOrchestrator) executeTestCases(
	ctx context.Context,
	claimed *protocol.ClaimResponse,
	workDir, caseDir, binaryPath string,
) (protocol.Verdict, []protocol.CaseResultReport, error) {
	o.updatePhaseBestEffort(ctx, claimed, protocol.PhaseRunning)
	finalVerdict := protocol.VerdictAC
	results := make([]protocol.CaseResultReport, 0, len(claimed.TestCases))

	for _, tc := range claimed.TestCases {
		if ctx.Err() != nil {
			return "", nil, ctx.Err()
		}
		report, err := o.runSingleCase(ctx, claimed, workDir, caseDir, binaryPath, tc)
		if err != nil {
			return "", nil, err
		}
		results = append(results, report)
		if report.Verdict != protocol.VerdictAC {
			finalVerdict = report.Verdict
			break
		}
	}
	return finalVerdict, results, nil
}

func (o *JudgeOrchestrator) runSingleCase(
	ctx context.Context,
	claimed *protocol.ClaimResponse,
	workDir, caseDir, binaryPath string,
	tc protocol.TestCaseMeta,
) (protocol.CaseResultReport, error) {
	runDir := filepath.Join(workDir, "run-"+tc.TestCaseID)
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		o.reportInfra(ctx, claimed, protocol.PhaseRunning, "RUNDIR_CREATE_FAILED", err.Error())
		return protocol.CaseResultReport{}, err
	}
	inPath := filepath.Join(caseDir, tc.TestCaseID+".in")
	expPath := filepath.Join(caseDir, tc.TestCaseID+".out")

	runRes, err := o.sandbox.Run(ctx, runDir, binaryPath, inPath, claimed.Limits)
	if err != nil || (runRes != nil && runRes.InfraFailure) {
		code := "SANDBOX_RUN_ERROR"
		if runRes != nil && runRes.InfraCode != "" {
			code = runRes.InfraCode
		}
		if err == nil {
			err = errors.New(code)
		}
		o.reportInfra(ctx, claimed, protocol.PhaseRunning, code, err.Error())
		return protocol.CaseResultReport{}, err
	}

	// 统一优先级判定：基础设施错误 -> MLE -> OLE -> TLE -> RE -> 输出比较（§4.8.4）
	verdict := classifyRunVerdict(runRes)
	if verdict == protocol.VerdictAC {
		ok, cmpErr := o.compareFiles(runRes.OutputPath, expPath, claimed.CheckerType)
		if cmpErr != nil {
			o.reportInfra(ctx, claimed, protocol.PhaseRunning, "CHECKER_ERROR", cmpErr.Error())
			return protocol.CaseResultReport{}, cmpErr
		}
		if !ok {
			verdict = protocol.VerdictWA
		}
	}

	var preview *string
	if tc.IsSample && runRes.OutputPath != "" {
		preview = readPreview(runRes.OutputPath, samplePreviewMaxBytes)
	}
	return protocol.CaseResultReport{
		TestCaseID:          tc.TestCaseID,
		Verdict:             verdict,
		CPUMS:               runRes.CPUMS,
		WallMS:              runRes.WallMS,
		MemoryKB:            runRes.MemoryKB,
		ExitCode:            &runRes.ExitCode,
		TermSignal:          runRes.TermSignal,
		SampleOutputPreview: preview,
	}, nil
}

func (o *JudgeOrchestrator) updatePhaseBestEffort(ctx context.Context, claimed *protocol.ClaimResponse, phase protocol.JudgePhase) {
	if err := o.client.UpdatePhase(ctx, claimed.AttemptID, claimed.LeaseToken, phase); err != nil {
		o.logger.Warn("update phase failed", "attemptId", claimed.AttemptID, "phase", phase, "error", err)
	}
}

func (o *JudgeOrchestrator) downloadAndVerify(ctx context.Context, attemptID, caseID string, kind protocol.ArtifactKind, token, dstPath, expectedHash string) error {
	f, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()

	hasher := sha256.New()
	if err := o.client.DownloadArtifact(ctx, attemptID, caseID, kind, token, io.MultiWriter(f, hasher)); err != nil {
		return err
	}
	actualHash := hex.EncodeToString(hasher.Sum(nil))
	if actualHash != expectedHash {
		return fmt.Errorf("hash mismatch for case %s (%s): got %s want %s", caseID, kind, actualHash, expectedHash)
	}
	return nil
}

func (o *JudgeOrchestrator) compareFiles(actualPath, expectedPath string, mode protocol.CheckerType) (bool, error) {
	act, err := os.Open(actualPath)
	if err != nil {
		return false, err
	}
	defer act.Close()
	exp, err := os.Open(expectedPath)
	if err != nil {
		return false, err
	}
	defer exp.Close()
	return o.checker.Compare(act, exp, mode)
}

func (o *JudgeOrchestrator) submitFinalReport(ctx context.Context, claimed *protocol.ClaimResponse, verdict protocol.Verdict, compileLog *string, cases []protocol.CaseResultReport) error {
	payload := struct {
		Verdict protocol.Verdict            `json:"verdict"`
		Cases   []protocol.CaseResultReport `json:"cases"`
	}{Verdict: verdict, Cases: cases}
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal report payload: %w", err)
	}
	sum := sha256.Sum256(raw)

	_, err = o.client.ReportResult(ctx, claimed.AttemptID, protocol.ResultReportRequest{
		LeaseToken:  claimed.LeaseToken,
		Verdict:     verdict,
		CompileLog:  compileLog,
		ReportHash:  hex.EncodeToString(sum[:]),
		CaseResults: cases,
	})
	return err
}

func (o *JudgeOrchestrator) reportInfra(ctx context.Context, claimed *protocol.ClaimResponse, phase protocol.JudgePhase, code, msg string) {
	if len(msg) > 512 {
		msg = msg[:512]
	}
	if err := o.client.ReportInfraFailure(ctx, claimed.AttemptID, protocol.InfraFailureRequest{
		LeaseToken:     claimed.LeaseToken,
		InfraErrorCode: code,
		Phase:          phase,
		Message:        msg,
	}); err != nil {
		o.logger.Warn("report infra failure failed", "attemptId", claimed.AttemptID, "code", code, "error", err)
	}
}

func classifyRunVerdict(res *RunResult) protocol.Verdict {
	if res.HitMLE {
		return protocol.VerdictMLE
	}
	if res.HitOLE {
		return protocol.VerdictOLE
	}
	if res.HitTLE {
		return protocol.VerdictTLE
	}
	if res.TermSignal != nil || res.ExitCode != 0 {
		return protocol.VerdictRE
	}
	return protocol.VerdictAC
}

func readPreview(path string, maxBytes int64) *string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return nil
	}
	s := string(b)
	return &s
}
