package worker

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// CompileResult 表示隔离编译输出（对应 D02、§4.8.4-4.8.5）。
type CompileResult struct {
	BinaryPath   string
	Succeeded    bool
	CompileLog   string // 截断至 64 KiB 且清除主机路径
	InfraFailure bool
	InfraCode    string
}

// RunResult 表示单个测试点在沙箱中的执行事实（对应 §4.8.4-4.8.5）。
type RunResult struct {
	ExecutionID  string
	OutputPath   string
	ExitCode     int
	TermSignal   *uint16
	CPUMS        uint32
	WallMS       uint32
	MemoryKB     uint32
	HitTLE       bool
	HitMLE       bool
	HitOLE       bool
	InfraFailure bool
	InfraCode    string
}

// SandboxAdapter 定义隔离编译与执行适配器接口（对应 D02、§4.2 ADR-04、§4.8.5）。
type SandboxAdapter interface {
	Compile(ctx context.Context, workDir string, language protocol.Language, sourceCode string, envDigest string) (*CompileResult, error)
	Run(ctx context.Context, workDir string, binaryPath string, inputPath string, limits protocol.ExecutionLimits) (*RunResult, error)
	Terminate(ctx context.Context, executionID string) error
}

// OutputChecker 定义在可信 Worker 进程中运行的结果比对接口（对应 D02、§4.8.4）。
type OutputChecker interface {
	Compare(actual io.Reader, expected io.Reader, mode protocol.CheckerType) (bool, error)
}

// DefaultOutputChecker 实现 P0 的 EXACT 与 TOKENS 两种比对策略（对应 §4.8.4）。
type DefaultOutputChecker struct{}

// Compare 执行精确比对（CRLF->LF 归一化后逐字节比对）或词元比对（按 ASCII 空白拆分比较）。
func (DefaultOutputChecker) Compare(actual io.Reader, expected io.Reader, mode protocol.CheckerType) (bool, error) {
	actBytes, err := io.ReadAll(actual)
	if err != nil {
		return false, err
	}
	expBytes, err := io.ReadAll(expected)
	if err != nil {
		return false, err
	}

	switch mode {
	case protocol.CheckerExact:
		actNorm := bytes.ReplaceAll(actBytes, []byte("\r\n"), []byte("\n"))
		expNorm := bytes.ReplaceAll(expBytes, []byte("\r\n"), []byte("\n"))
		return bytes.Equal(actNorm, expNorm), nil
	case protocol.CheckerTokens:
		return compareTokensASCII(actBytes, expBytes), nil
	default:
		return false, fmt.Errorf("unsupported checker type: %s", mode)
	}
}

func compareTokensASCII(a, b []byte) bool {
	sa := bufio.NewScanner(bytes.NewReader(a))
	sb := bufio.NewScanner(bytes.NewReader(b))
	sa.Split(bufio.ScanWords)
	sb.Split(bufio.ScanWords)
	sa.Buffer(make([]byte, 4096), 1024*1024)
	sb.Buffer(make([]byte, 4096), 1024*1024)

	for {
		okA := sa.Scan()
		okB := sb.Scan()
		if okA != okB {
			return false
		}
		if !okA {
			return sa.Err() == nil && sb.Err() == nil
		}
		if sa.Text() != sb.Text() {
			return false
		}
	}
}

// IsolateSandboxAdapter 支持多语言（CPP17/C11/PY3/JAVA17）编译与受限执行：
// 在 Linux 宿主机且具备 isolate 可执行文件且启用 SANDBOX_MODE=isolate 时调用 isolate --cg；
// 在本地开发或无特权容器环境下退回为带进程组隔离、Wall/CPU/内存/输出四重上限监控的受限执行器。
type IsolateSandboxAdapter struct {
	boxIDBase int
	mode      string
	activeMu  sync.Mutex
	activePID map[string]int
	seq       atomic.Uint64
}

// NewIsolateSandboxAdapter 使用默认 process 模式创建沙箱适配器。
func NewIsolateSandboxAdapter(boxIDBase int) *IsolateSandboxAdapter {
	return NewIsolateSandboxAdapterWithMode(boxIDBase, "process")
}

// NewIsolateSandboxAdapterWithMode 使用显式指定的运行模式（process 或 isolate）创建沙箱适配器。
func NewIsolateSandboxAdapterWithMode(boxIDBase int, mode string) *IsolateSandboxAdapter {
	normalized := strings.ToLower(strings.TrimSpace(mode))
	if normalized == "" {
		normalized = "process"
	}
	return &IsolateSandboxAdapter{
		boxIDBase: boxIDBase,
		mode:      normalized,
		activePID: make(map[string]int),
	}
}

const (
	compileTimeout = 15 * time.Second
	prefixPython   = "python3:"
	prefixJava     = "java:"
)

// Compile 按语言编译源码并返回可执行产物引用及脱敏后的编译日志（截断至 64 KiB）。
func (a *IsolateSandboxAdapter) Compile(ctx context.Context, workDir string, language protocol.Language, sourceCode string, _ string) (*CompileResult, error) {
	if !protocol.IsSupportedLanguage(language) {
		return &CompileResult{InfraFailure: true, InfraCode: "UNSUPPORTED_LANGUAGE"}, nil
	}
	compCtx, cancel := context.WithTimeout(ctx, compileTimeout)
	defer cancel()

	var cmd *exec.Cmd
	var artifactRef string

	switch language {
	case protocol.LangCPP17:
		srcPath := filepath.Join(workDir, "main.cpp")
		binPath := filepath.Join(workDir, "main")
		if err := os.WriteFile(srcPath, []byte(sourceCode), 0o600); err != nil {
			return &CompileResult{InfraFailure: true, InfraCode: "SANDBOX_PREP_ERROR"}, err
		}
		cmd = exec.CommandContext(compCtx, "g++", "-std=c++17", "-O2", "-pipe", srcPath, "-o", binPath)
		artifactRef = binPath

	case protocol.LangC11:
		srcPath := filepath.Join(workDir, "main.c")
		binPath := filepath.Join(workDir, "main")
		if err := os.WriteFile(srcPath, []byte(sourceCode), 0o600); err != nil {
			return &CompileResult{InfraFailure: true, InfraCode: "SANDBOX_PREP_ERROR"}, err
		}
		cmd = exec.CommandContext(compCtx, "gcc", "-std=c11", "-O2", "-pipe", srcPath, "-o", binPath)
		artifactRef = binPath

	case protocol.LangPY3:
		srcPath := filepath.Join(workDir, "main.py")
		if err := os.WriteFile(srcPath, []byte(sourceCode), 0o600); err != nil {
			return &CompileResult{InfraFailure: true, InfraCode: "SANDBOX_PREP_ERROR"}, err
		}
		cmd = exec.CommandContext(compCtx, "python3", "-m", "py_compile", srcPath)
		artifactRef = prefixPython + srcPath

	case protocol.LangJAVA17:
		srcPath := filepath.Join(workDir, "Main.java")
		if err := os.WriteFile(srcPath, []byte(sourceCode), 0o600); err != nil {
			return &CompileResult{InfraFailure: true, InfraCode: "SANDBOX_PREP_ERROR"}, err
		}
		cmd = exec.CommandContext(compCtx, "javac", "-encoding", "UTF-8", "-d", workDir, srcPath)
		artifactRef = prefixJava + workDir
	}

	cmd.Dir = workDir
	out, err := cmd.CombinedOutput()
	logStr := sanitizeCompileLog(string(out), workDir)
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return &CompileResult{InfraFailure: true, InfraCode: "COMPILER_UNAVAILABLE", CompileLog: logStr}, err
		}
		if compCtx.Err() != nil {
			return &CompileResult{InfraFailure: true, InfraCode: "COMPILE_TIMEOUT", CompileLog: logStr}, compCtx.Err()
		}
		return &CompileResult{Succeeded: false, CompileLog: logStr}, nil
	}
	return &CompileResult{
		BinaryPath: artifactRef,
		Succeeded:  true,
		CompileLog: logStr,
	}, nil
}

// limitedFileWriter 写入 stdout 文件并在超出 outputLimitBytes 时立即触发 OLE 中断回调。
type limitedFileWriter struct {
	f         *os.File
	limit     int64
	written   int64
	exceeded  atomic.Bool
	onExceed  func()
	closeOnce sync.Once
}

func (w *limitedFileWriter) Write(p []byte) (int, error) {
	if w.limit <= 0 {
		return w.f.Write(p)
	}
	if w.written+int64(len(p)) > w.limit {
		remain := w.limit - w.written
		if remain > 0 {
			// 超出输出限制后尽力写入剩余配额，写失败不影响立即触发的 OLE 中断。
			_, _ = w.f.Write(p[:remain])
			w.written += remain
		}
		if w.exceeded.CompareAndSwap(false, true) && w.onExceed != nil {
			w.onExceed()
		}
		return 0, io.ErrShortWrite
	}
	n, err := w.f.Write(p)
	w.written += int64(n)
	return n, err
}

// Run 在受限沙箱中执行单个测试点并采集 CPU、Wall、峰值内存及退出状态。
func (a *IsolateSandboxAdapter) Run(ctx context.Context, workDir string, binaryPath string, inputPath string, limits protocol.ExecutionLimits) (*RunResult, error) {
	if a.mode == "isolate" && runtime.GOOS == "linux" {
		if _, err := exec.LookPath("isolate"); err == nil && !strings.HasPrefix(binaryPath, prefixPython) && !strings.HasPrefix(binaryPath, prefixJava) {
			return a.runWithIsolate(ctx, workDir, binaryPath, inputPath, limits)
		}
	}
	return a.runWithProcessGroup(ctx, workDir, binaryPath, inputPath, limits)
}

func (a *IsolateSandboxAdapter) runWithProcessGroup(ctx context.Context, workDir string, binaryPath string, inputPath string, limits protocol.ExecutionLimits) (*RunResult, error) {
	outPath := filepath.Join(workDir, "stdout.out")
	inFile, err := os.Open(inputPath)
	if err != nil {
		return &RunResult{InfraFailure: true, InfraCode: "ARTIFACT_OPEN_ERROR"}, err
	}
	defer inFile.Close()

	outFile, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return &RunResult{InfraFailure: true, InfraCode: "SANDBOX_IO_ERROR"}, err
	}
	defer outFile.Close()

	runCtx, cancel := context.WithTimeout(ctx, computeWallLimit(limits))
	defer cancel()

	cmd := buildRunCommand(workDir, binaryPath, limits)
	cmd.Stdin = inFile

	execID := fmt.Sprintf("exec-%d", a.seq.Add(1))
	killGroup := newProcessGroupKiller(cmd)

	limWriter := &limitedFileWriter{
		f:        outFile,
		limit:    resolveOutputLimit(limits),
		onExceed: killGroup,
	}
	cmd.Stdout = limWriter
	// stderr 也受限丢弃/截断，防止通过 stderr 绕过输出限制
	cmd.Stderr = io.Discard

	start := time.Now()
	if err := cmd.Start(); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return &RunResult{InfraFailure: true, InfraCode: "RUNTIME_UNAVAILABLE"}, err
		}
		return &RunResult{InfraFailure: true, InfraCode: "SANDBOX_EXEC_ERROR"}, err
	}

	a.trackActivePID(execID, cmd.Process.Pid)
	defer func() {
		a.untrackActivePID(execID)
		killGroup()
	}()

	waitErr, timedOut := waitCommandWithContext(runCtx, cmd, killGroup)
	wallMS := uint32(time.Since(start).Milliseconds())
	cpuMS, memKB := extractResourceUsage(cmd.ProcessState)

	res := &RunResult{
		ExecutionID: execID,
		OutputPath:  outPath,
		CPUMS:       cpuMS,
		WallMS:      wallMS,
		MemoryKB:    memKB,
		HitOLE:      limWriter.exceeded.Load(),
		HitMLE:      limits.MemoryLimitKB > 0 && memKB > limits.MemoryLimitKB,
		HitTLE:      timedOut || (limits.TimeLimitMS > 0 && cpuMS > limits.TimeLimitMS) || (limits.WallLimitMS > 0 && wallMS > limits.WallLimitMS),
	}
	return populateRunExitStatus(res, waitErr)
}

func computeWallLimit(limits protocol.ExecutionLimits) time.Duration {
	wallLimit := time.Duration(limits.WallLimitMS) * time.Millisecond
	if wallLimit <= 0 {
		wallLimit = 3 * time.Second
	}
	if limits.TimeLimitMS > 0 {
		minWall := time.Duration(limits.TimeLimitMS)*time.Millisecond + 300*time.Millisecond
		if wallLimit < minWall {
			wallLimit = minWall
		}
	}
	return wallLimit
}

func resolveOutputLimit(limits protocol.ExecutionLimits) int64 {
	if limits.OutputLimitBytes > 0 {
		return int64(limits.OutputLimitBytes)
	}
	return 1024 * 1024
}

func buildRunCommand(workDir, binaryPath string, limits protocol.ExecutionLimits) *exec.Cmd {
	var cmd *exec.Cmd
	switch {
	case strings.HasPrefix(binaryPath, prefixPython):
		script := strings.TrimPrefix(binaryPath, prefixPython)
		cmd = exec.Command("python3", "-I", script)
	case strings.HasPrefix(binaryPath, prefixJava):
		classDir := strings.TrimPrefix(binaryPath, prefixJava)
		memMB := limits.MemoryLimitKB / 1024
		if memMB < 64 {
			memMB = 64
		}
		cmd = exec.Command("java", fmt.Sprintf("-Xmx%dm", memMB), "-XX:+UseSerialGC", "-cp", classDir, "Main")
	default:
		cmd = exec.Command(binaryPath)
	}
	cmd.Dir = workDir
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/local/bin", "LANG=C.UTF-8"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd
}

func newProcessGroupKiller(cmd *exec.Cmd) func() {
	var killOnce sync.Once
	return func() {
		killOnce.Do(func() {
			if cmd.Process != nil && cmd.Process.Pid > 0 {
				// 进程可能已退出，ESRCH 可安全忽略。
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
		})
	}
}

func (a *IsolateSandboxAdapter) trackActivePID(execID string, pid int) {
	a.activeMu.Lock()
	a.activePID[execID] = pid
	a.activeMu.Unlock()
}

func (a *IsolateSandboxAdapter) untrackActivePID(execID string) {
	a.activeMu.Lock()
	delete(a.activePID, execID)
	a.activeMu.Unlock()
}

func waitCommandWithContext(runCtx context.Context, cmd *exec.Cmd, killGroup func()) (error, bool) {
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()
	select {
	case waitErr := <-waitDone:
		return waitErr, false
	case <-runCtx.Done():
		killGroup()
		return <-waitDone, true
	}
}

func extractResourceUsage(ps *os.ProcessState) (cpuMS, memKB uint32) {
	if ps == nil {
		return 0, 0
	}
	ru, ok := ps.SysUsage().(*syscall.Rusage)
	if !ok || ru == nil {
		return 0, 0
	}
	userMS := ru.Utime.Sec*1000 + int64(ru.Utime.Usec)/1000
	sysMS := ru.Stime.Sec*1000 + int64(ru.Stime.Usec)/1000
	if userMS+sysMS > 0 {
		cpuMS = uint32(userMS + sysMS)
	}
	if runtime.GOOS == "darwin" {
		memKB = uint32(ru.Maxrss / 1024)
	} else {
		memKB = uint32(ru.Maxrss)
	}
	return cpuMS, memKB
}

func populateRunExitStatus(res *RunResult, waitErr error) (*RunResult, error) {
	if waitErr == nil {
		return res, nil
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			sig := uint16(ws.Signal())
			res.TermSignal = &sig
			res.ExitCode = 128 + int(sig)
		} else {
			res.ExitCode = exitErr.ExitCode()
		}
		return res, nil
	}
	if !res.HitTLE && !res.HitOLE && !res.HitMLE {
		return &RunResult{InfraFailure: true, InfraCode: "SANDBOX_WAIT_ERROR"}, waitErr
	}
	return res, nil
}

// runWithIsolate 适配 Linux 生产环境 isolate --cg 强隔离执行（对应 ADR-04、§4.8.5）。
func (a *IsolateSandboxAdapter) runWithIsolate(ctx context.Context, workDir string, binaryPath string, inputPath string, limits protocol.ExecutionLimits) (*RunResult, error) {
	boxID := a.boxIDBase + int(a.seq.Add(1)%100)
	boxStr := strconv.Itoa(boxID)
	metaPath := filepath.Join(workDir, "isolate.meta")
	outPath := filepath.Join(workDir, "stdout.out")

	initOut, err := exec.CommandContext(ctx, "isolate", "--cg", "-b", boxStr, "--init").CombinedOutput()
	if err != nil {
		return &RunResult{InfraFailure: true, InfraCode: "ISOLATE_INIT_FAILED"}, fmt.Errorf("isolate init: %w (%s)", err, string(initOut))
	}
	defer func() {
		// 沙箱清理属 best-effort 收尾，避免覆盖主运行返回结果。
		_ = exec.Command("isolate", "--cg", "-b", boxStr, "--cleanup").Run()
	}()

	boxDir := filepath.Join(strings.TrimSpace(string(initOut)), "box")
	boxBin := filepath.Join(boxDir, "main")
	binBytes, err := os.ReadFile(binaryPath)
	if err != nil {
		return &RunResult{InfraFailure: true, InfraCode: "ISOLATE_COPY_FAILED"}, err
	}
	if err := os.WriteFile(boxBin, binBytes, 0o755); err != nil {
		return &RunResult{InfraFailure: true, InfraCode: "ISOLATE_COPY_FAILED"}, err
	}

	timeSec := fmt.Sprintf("%.3f", float64(limits.TimeLimitMS)/1000.0)
	wallSec := fmt.Sprintf("%.3f", float64(limits.WallLimitMS)/1000.0)
	fsizeKB := strconv.Itoa(int((limits.OutputLimitBytes + 1023) / 1024))
	memKB := strconv.Itoa(int(limits.MemoryLimitKB))

	args := []string{
		"--cg", "-b", boxStr,
		"--processes=16",
		"--time=" + timeSec,
		"--wall-time=" + wallSec,
		"--cg-mem=" + memKB,
		"--fsize=" + fsizeKB,
		"--meta=" + metaPath,
		"--stdin=" + inputPath,
		"--stdout=" + outPath,
		"--stderr=/dev/null",
		"--run", "--", "./main",
	}
	// isolate 在用户程序非零退出、超时或超内存时均返回非 0，真实结果由后续 meta 文件解析。
	_ = exec.CommandContext(ctx, "isolate", args...).Run()

	meta := parseIsolateMeta(metaPath)
	res := &RunResult{
		ExecutionID: "isolate-" + boxStr,
		OutputPath:  outPath,
	}
	if v, err := strconv.ParseFloat(meta["time"], 64); err == nil {
		res.CPUMS = uint32(v * 1000)
	}
	if v, err := strconv.ParseFloat(meta["time-wall"], 64); err == nil {
		res.WallMS = uint32(v * 1000)
	}
	if v, err := strconv.Atoi(meta["cg-mem"]); err == nil && v > 0 {
		res.MemoryKB = uint32(v)
	}
	if v, err := strconv.Atoi(meta["exitcode"]); err == nil {
		res.ExitCode = v
	}
	if v, err := strconv.Atoi(meta["exitsig"]); err == nil && v > 0 {
		sig := uint16(v)
		res.TermSignal = &sig
	}
	if meta["cg-oom-killed"] == "1" || (limits.MemoryLimitKB > 0 && res.MemoryKB > limits.MemoryLimitKB) {
		res.HitMLE = true
	}
	if meta["status"] == "TO" {
		res.HitTLE = true
	}
	if st, err := os.Stat(outPath); err == nil && limits.OutputLimitBytes > 0 && st.Size() > int64(limits.OutputLimitBytes) {
		res.HitOLE = true
	}
	if meta["status"] == "XX" {
		res.InfraFailure = true
		res.InfraCode = "ISOLATE_INTERNAL_ERROR"
	}
	return res, nil
}

func parseIsolateMeta(path string) map[string]string {
	out := make(map[string]string)
	b, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), ":"); ok {
			out[k] = v
		}
	}
	return out
}

// Terminate 按 executionID 向对应活跃进程组发送 SIGKILL 强制终止执行。
func (a *IsolateSandboxAdapter) Terminate(_ context.Context, executionID string) error {
	a.activeMu.Lock()
	pid, ok := a.activePID[executionID]
	a.activeMu.Unlock()
	if ok && pid > 0 {
		// 目标进程组可能已自然退出，ESRCH 可安全忽略。
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
	return nil
}

func sanitizeCompileLog(raw, workDir string) string {
	cleaned := strings.ReplaceAll(raw, workDir+"/", "")
	cleaned = strings.ReplaceAll(cleaned, workDir, "")
	const maxLog = 64 * 1024
	if len(cleaned) > maxLog {
		return cleaned[:maxLog]
	}
	return cleaned
}
