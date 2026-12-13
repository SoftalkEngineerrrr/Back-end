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
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

const (
	attemptWatchdogTimeout = 90 * time.Second // 单次尝试总 wall watchdog 为 90 秒（§4.8.5）
	heartbeatInterval      = 5 * time.Second  // 租约续期心跳周期（§4.2、S02）
	infraReportTimeout     = 5 * time.Second  // 独立基础设施故障上报上下文超时（ISSUE-011）
	finalReportTimeout     = 10 * time.Second // 独立终态回报上下文超时
	samplePreviewMaxBytes  = 4096             // 公开样例输出预览截断上限（字节）
	infraMsgMaxBytes       = 512              // 基础设施错误消息截断上限（字节）
)

var (
	// errAttemptReported 标记此次尝试已成功上报基础设施故障至主应用，调用方无需再 Nack 重投同一已领取 attempt。
	errAttemptReported      = errors.New("attempt infra failure reported")
	errArtifactHashMismatch = errors.New("artifact hash mismatch")
)

// JudgeOrchestrator 编排单次评测的领取、心跳、隔离编译、逐点下载与运行比对、结果回报（对应 A02、S02、D02）。
type JudgeOrchestrator struct {
	workerID string
	client   JudgeClient
	sandbox  SandboxAdapter
	checker  OutputChecker
	logger   *slog.Logger
}

// NewJudgeOrchestrator 构造评测编排器。
func NewJudgeOrchestrator(workerID string, client JudgeClient, sandbox SandboxAdapter, checker OutputChecker, logger *slog.Logger) *JudgeOrchestrator {
	if logger == nil {
		logger = slog.Default()
	}
	return &JudgeOrchestrator{
		workerID: workerID,
		client:   client,
		sandbox:  sandbox,
		checker:  checker,
		logger:   logger,
	}
}

func isClaimTerminalError(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusNotFound || apiErr.StatusCode == http.StatusConflict
	}
	return false
}

// Judge 执行完整评测流程：
// 领取（区分 404/409 丢弃与 5xx/网络错重投）-> 心跳续约 -> 先隔离编译（零测试点暴露）-> 逐点按需下载输入运行、运行后再下载期望输出比对 -> 回报 -> defer 清理临时目录（ISSUE-001/003/011）。
func (o *JudgeOrchestrator) Judge(parentCtx context.Context, task protocol.OutboxMessage) error {
	ctx, cancel := context.WithTimeout(parentCtx, attemptWatchdogTimeout)
	defer cancel()

	claimed, err := o.client.Claim(ctx, task.AttemptID, o.workerID)
	if err != nil {
		// 仅 404（不存在）或 409（已终态/已被其他 Worker 抢占）可视为重复通知直接 Ack 丢弃（ISSUE-003）。
		if isClaimTerminalError(err) {
			o.logger.Info("claim attempt terminal or already claimed, discarding message", "attemptId", task.AttemptID, "error", err)
			return nil
		}
		// 5xx、网络故障或超时属于瞬态错误，必须返回 error 交由队列退避 Nack 重投。
		o.logger.Warn("claim attempt failed transiently, will nack", "attemptId", task.AttemptID, "error", err)
		return fmt.Errorf("claim attempt %s: %w", task.AttemptID, err)
	}

	workDir, err := os.MkdirTemp("", "judge-"+claimed.AttemptID+"-*")
	if err != nil {
		reported := o.reportInfra(claimed, protocol.PhasePreparing, "WORKDIR_CREATE_FAILED", err.Error())
		return wrapInfraError(err, reported)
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

	// ISSUE-001：先隔离编译再逐点下载测试数据，严禁编译前把全量隐藏测试点落盘至同 UID 可读目录。
	compRes, err := o.compileSubmission(ctx, claimed, workDir)
	if err != nil {
		return err
	}
	if !compRes.Succeeded {
		return o.submitFinalReport(claimed, protocol.VerdictCE, &compRes.CompileLog, nil)
	}

	finalVerdict, results, err := o.executeTestCases(ctx, claimed, workDir, compRes.BinaryPath)
	if err != nil {
		return err
	}

	o.updatePhaseBestEffort(ctx, claimed, protocol.PhaseReporting)
	return o.submitFinalReport(claimed, finalVerdict, &compRes.CompileLog, results)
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

func (o *JudgeOrchestrator) compileSubmission(ctx context.Context, claimed *protocol.ClaimResponse, workDir string) (*CompileResult, error) {
	o.updatePhaseBestEffort(ctx, claimed, protocol.PhaseCompiling)
	compileDir := filepath.Join(workDir, "compile")
	if err := os.MkdirAll(compileDir, 0o700); err != nil {
		reported := o.reportInfra(claimed, protocol.PhaseCompiling, "COMPILE_DIR_CREATE_FAILED", err.Error())
		return nil, wrapInfraError(err, reported)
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
		reported := o.reportInfra(claimed, protocol.PhaseCompiling, code, err.Error())
		return nil, wrapInfraError(err, reported)
	}
	return compRes, nil
}

func (o *JudgeOrchestrator) executeTestCases(
	ctx context.Context,
	claimed *protocol.ClaimResponse,
	workDir, binaryPath string,
) (protocol.Verdict, []protocol.CaseResultReport, error) {
	if len(claimed.TestCases) == 0 {
		err := errors.New("claimed attempt contains zero test cases")
		reported := o.reportInfra(claimed, protocol.PhaseRunning, "NO_TEST_CASES", err.Error())
		return "", nil, wrapInfraError(err, reported)
	}
	o.updatePhaseBestEffort(ctx, claimed, protocol.PhaseRunning)
	finalVerdict := protocol.VerdictAC
	results := make([]protocol.CaseResultReport, 0, len(claimed.TestCases))

	for _, tc := range claimed.TestCases {
		if ctx.Err() != nil {
			reported := o.reportInfra(claimed, protocol.PhaseRunning, "WORKER_CONTEXT_CANCELED", ctx.Err().Error())
			return "", nil, wrapInfraError(ctx.Err(), reported)
		}
		report, err := o.runSingleCase(ctx, claimed, workDir, binaryPath, tc)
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
	workDir, binaryPath string,
	tc protocol.TestCaseMeta,
) (protocol.CaseResultReport, error) {
	runDir := filepath.Join(workDir, "run-"+tc.TestCaseID)
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		reported := o.reportInfra(claimed, protocol.PhaseRunning, "RUNDIR_CREATE_FAILED", err.Error())
		return protocol.CaseResultReport{}, wrapInfraError(err, reported)
	}
	defer func() {
		_ = os.RemoveAll(runDir)
	}()

	// 按单测点隔离写入输入文件，且运行期绝不预先下载任何期望输出 .out 文件（ISSUE-001）。
	inDir := filepath.Join(workDir, "in-"+tc.TestCaseID)
	if err := os.MkdirAll(inDir, 0o700); err != nil {
		reported := o.reportInfra(claimed, protocol.PhasePreparing, "CASEDIR_CREATE_FAILED", err.Error())
		return protocol.CaseResultReport{}, wrapInfraError(err, reported)
	}
	defer func() {
		_ = os.RemoveAll(inDir)
	}()

	inPath := filepath.Join(inDir, "input.dat")
	if err := o.downloadAndVerify(ctx, claimed.AttemptID, tc.TestCaseID, protocol.ArtifactInput, claimed.LeaseToken, inPath, tc.InputHash); err != nil {
		code := classifyArtifactError(err)
		reported := o.reportInfra(claimed, protocol.PhasePreparing, code, err.Error())
		return protocol.CaseResultReport{}, wrapInfraError(err, reported)
	}

	runRes, err := o.sandbox.Run(ctx, runDir, binaryPath, inPath, claimed.Limits)
	// ISSUE-011：若父上下文被取消（SIGTERM / 心跳失败 / Watchdog），严禁产出学生 TLE 或提交终态判定。
	if ctx.Err() != nil {
		code := "WORKER_CONTEXT_CANCELED"
		if runRes != nil && runRes.InfraCode != "" {
			code = runRes.InfraCode
		}
		reported := o.reportInfra(claimed, protocol.PhaseRunning, code, ctx.Err().Error())
		return protocol.CaseResultReport{}, wrapInfraError(ctx.Err(), reported)
	}
	if err != nil || (runRes != nil && runRes.InfraFailure) {
		code := "SANDBOX_RUN_ERROR"
		if runRes != nil && runRes.InfraCode != "" {
			code = runRes.InfraCode
		}
		if err == nil {
			err = errors.New(code)
		}
		reported := o.reportInfra(claimed, protocol.PhaseRunning, code, err.Error())
		return protocol.CaseResultReport{}, wrapInfraError(err, reported)
	}

	// 统一优先级判定：基础设施错误 -> MLE -> OLE -> TLE -> RE -> 输出比较（§4.8.4）
	verdict := classifyRunVerdict(runRes)
	if verdict == protocol.VerdictAC {
		// 仅在不可信用户进程彻底退出后，才下载当前测试点的期望输出并比对，杜绝运行期读取 .out。
		expDir := filepath.Join(workDir, "exp-"+tc.TestCaseID)
		if err := os.MkdirAll(expDir, 0o700); err != nil {
			reported := o.reportInfra(claimed, protocol.PhaseRunning, "CASEDIR_CREATE_FAILED", err.Error())
			return protocol.CaseResultReport{}, wrapInfraError(err, reported)
		}
		defer func() {
			_ = os.RemoveAll(expDir)
		}()
		expPath := filepath.Join(expDir, "expected.dat")
		if err := o.downloadAndVerify(ctx, claimed.AttemptID, tc.TestCaseID, protocol.ArtifactExpected, claimed.LeaseToken, expPath, tc.ExpectedHash); err != nil {
			code := classifyArtifactError(err)
			reported := o.reportInfra(claimed, protocol.PhaseRunning, code, err.Error())
			return protocol.CaseResultReport{}, wrapInfraError(err, reported)
		}

		ok, cmpErr := o.compareFiles(runRes.OutputPath, expPath, claimed.CheckerType)
		if cmpErr != nil {
			reported := o.reportInfra(claimed, protocol.PhaseRunning, "CHECKER_ERROR", cmpErr.Error())
			return protocol.CaseResultReport{}, wrapInfraError(cmpErr, reported)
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

func classifyArtifactError(err error) string {
	if errors.Is(err, errArtifactHashMismatch) {
		return "ARTIFACT_HASH_MISMATCH"
	}
	return "ARTIFACT_DOWNLOAD_FAILED"
}

func wrapInfraError(err error, reported bool) error {
	if err == nil {
		return nil
	}
	if reported {
		return fmt.Errorf("%w: %w", errAttemptReported, err)
	}
	return err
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
		return fmt.Errorf("download artifact %s (%s): %w", caseID, kind, err)
	}
	actualHash := hex.EncodeToString(hasher.Sum(nil))
	if actualHash != expectedHash {
		return fmt.Errorf("%w for case %s (%s): got %s want %s", errArtifactHashMismatch, caseID, kind, actualHash, expectedHash)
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

func (o *JudgeOrchestrator) submitFinalReport(claimed *protocol.ClaimResponse, verdict protocol.Verdict, compileLog *string, cases []protocol.CaseResultReport) error {
	payload := struct {
		Verdict protocol.Verdict            `json:"verdict"`
		Cases   []protocol.CaseResultReport `json:"cases"`
	}{Verdict: verdict, Cases: cases}
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal report payload: %w", err)
	}
	sum := sha256.Sum256(raw)

	req := protocol.ResultReportRequest{
		LeaseToken:  claimed.LeaseToken,
		Verdict:     verdict,
		CompileLog:  compileLog,
		ReportHash:  hex.EncodeToString(sum[:]),
		CaseResults: cases,
	}

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		reportCtx, cancel := context.WithTimeout(context.Background(), finalReportTimeout)
		_, err = o.client.ReportResult(reportCtx, claimed.AttemptID, req)
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 {
			// 4xx（如租约失效 409 或参数错误）无需重试。
			return err
		}
		if attempt < 2 {
			time.Sleep(200 * time.Millisecond)
		}
	}
	return lastErr
}

// reportInfra 使用独立 context.Background()+5s 上下文上报故障，避免复用已取消的 ctx 导致上报必败（ISSUE-011）。
func (o *JudgeOrchestrator) reportInfra(claimed *protocol.ClaimResponse, phase protocol.JudgePhase, code, msg string) bool {
	msg = truncateUTF8Bytes(msg, infraMsgMaxBytes)
	reportCtx, cancel := context.WithTimeout(context.Background(), infraReportTimeout)
	defer cancel()

	if err := o.client.ReportInfraFailure(reportCtx, claimed.AttemptID, protocol.InfraFailureRequest{
		LeaseToken:     claimed.LeaseToken,
		InfraErrorCode: code,
		Phase:          phase,
		Message:        msg,
	}); err != nil {
		o.logger.Warn("report infra failure failed", "attemptId", claimed.AttemptID, "code", code, "error", err)
		return false
	}
	return true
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
	s := truncateUTF8Bytes(string(b), int(maxBytes))
	return &s
}
