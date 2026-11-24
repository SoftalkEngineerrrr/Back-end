package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

const attemptWatchdogTimeout = 90 * time.Second // 单次尝试总 wall watchdog 为 90 秒（§4.8.5）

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

// Judge 执行 A02 完整流程：领取 -> 心跳续约 -> 编译 -> 逐点运行与比对 -> 回报 -> defer 清理临时目录与进程树。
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
		_ = o.client.ReportInfraFailure(ctx, claimed.AttemptID, protocol.InfraFailureRequest{
			LeaseToken:     claimed.LeaseToken,
			InfraErrorCode: "WORKDIR_CREATE_FAILED",
			Phase:          protocol.PhasePreparing,
			Message:        err.Error(),
		})
		return err
	}
	defer func() {
		_ = os.RemoveAll(workDir)
	}()

	// 独立监督 goroutine 每 5 秒发送心跳，租约失效或任务结束立即取消主上下文（§4.2、S02）
	hbDone := make(chan struct{})
	go func() {
		defer close(hbDone)
		ticker := time.NewTicker(5 * time.Second)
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
	defer func() {
		cancel()
		<-hbDone
	}()

	// 1. 准备并校验测试点 SHA-256（§4.8.4、A02）
	caseDir := filepath.Join(workDir, "cases")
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

	// 2. 隔离编译（§4.8.4、A02）
	_ = o.client.UpdatePhase(ctx, claimed.AttemptID, claimed.LeaseToken, protocol.PhaseCompiling)
	compileDir := filepath.Join(workDir, "compile")
	_ = os.MkdirAll(compileDir, 0o700)
	compRes, err := o.sandbox.Compile(ctx, compileDir, claimed.Language, claimed.SourceCode, claimed.EnvironmentDigest)
	if err != nil || (compRes != nil && compRes.InfraFailure) {
		code := "COMPILE_INFRA_ERROR"
		if compRes != nil && compRes.InfraCode != "" {
			code = compRes.InfraCode
		}
		o.reportInfra(ctx, claimed, protocol.PhaseCompiling, code, fmt.Sprintf("%v", err))
		return err
	}
	if !compRes.Succeeded {
		return o.submitFinalReport(ctx, claimed, protocol.VerdictCE, &compRes.CompileLog, nil)
	}

	// 3. 按 ordinal 顺序逐点执行，首个非 AC 立即结束（对应 §4.8.4、A02）
	_ = o.client.UpdatePhase(ctx, claimed.AttemptID, claimed.LeaseToken, protocol.PhaseRunning)
	finalVerdict := protocol.VerdictAC
	results := make([]protocol.CaseResultReport, 0, len(claimed.TestCases))

	for _, tc := range claimed.TestCases {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		runDir := filepath.Join(workDir, "run-"+tc.TestCaseID)
		_ = os.MkdirAll(runDir, 0o700)
		inPath := filepath.Join(caseDir, tc.TestCaseID+".in")
		expPath := filepath.Join(caseDir, tc.TestCaseID+".out")

		runRes, err := o.sandbox.Run(ctx, runDir, compRes.BinaryPath, inPath, claimed.Limits)
		if err != nil || (runRes != nil && runRes.InfraFailure) {
			code := "SANDBOX_RUN_ERROR"
			if runRes != nil && runRes.InfraCode != "" {
				code = runRes.InfraCode
			}
			o.reportInfra(ctx, claimed, protocol.PhaseRunning, code, fmt.Sprintf("%v", err))
			return err
		}

		// 统一优先级判定：基础设施错误 -> MLE -> OLE -> TLE -> RE -> 输出比较（§4.8.4）
		verdict := classifyRunVerdict(runRes)
		if verdict == protocol.VerdictAC {
			ok, cmpErr := o.compareFiles(runRes.OutputPath, expPath, claimed.CheckerType)
			if cmpErr != nil {
				o.reportInfra(ctx, claimed, protocol.PhaseRunning, "CHECKER_ERROR", cmpErr.Error())
				return cmpErr
			}
			if !ok {
				verdict = protocol.VerdictWA
			}
		}

		var preview *string
		if tc.IsSample && runRes.OutputPath != "" {
			preview = readPreview(runRes.OutputPath, 4096)
		}
		results = append(results, protocol.CaseResultReport{
			TestCaseID:          tc.TestCaseID,
			Verdict:             verdict,
			CPUMS:               runRes.CPUMS,
			WallMS:              runRes.WallMS,
			MemoryKB:            runRes.MemoryKB,
			ExitCode:            &runRes.ExitCode,
			TermSignal:          runRes.TermSignal,
			SampleOutputPreview: preview,
		})

		if verdict != protocol.VerdictAC {
			finalVerdict = verdict
			break
		}
	}

	// 4. 结构化回报（§4.8.4、A02）
	_ = o.client.UpdatePhase(ctx, claimed.AttemptID, claimed.LeaseToken, protocol.PhaseReporting)
	return o.submitFinalReport(ctx, claimed, finalVerdict, &compRes.CompileLog, results)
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
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)

	_, err := o.client.ReportResult(ctx, claimed.AttemptID, protocol.ResultReportRequest{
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
	_ = o.client.ReportInfraFailure(ctx, claimed.AttemptID, protocol.InfraFailureRequest{
		LeaseToken:     claimed.LeaseToken,
		InfraErrorCode: code,
		Phase:          phase,
		Message:        msg,
	})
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
