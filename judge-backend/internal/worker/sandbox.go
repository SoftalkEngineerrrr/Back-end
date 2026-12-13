package worker

import (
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
	"unicode/utf8"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// CompileResult 表示隔离编译输出（对应 D02、§4.8.4-4.8.5）。
type CompileResult struct {
	BinaryPath   string
	Succeeded    bool
	CompileLog   string // 按合法 UTF-8 截断至 ≤60000 字节且清除主机路径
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

// Compare 执行精确比对（CRLF->LF 归一化后逐字节比对）或词元比对（按纯 ASCII 空白拆分比较）。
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

func isASCIIWhitespace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f'
}

func nextASCIIToken(buf []byte, pos int) (start, end int, ok bool) {
	n := len(buf)
	for pos < n && isASCIIWhitespace(buf[pos]) {
		pos++
	}
	if pos >= n {
		return n, n, false
	}
	start = pos
	for pos < n && !isASCIIWhitespace(buf[pos]) {
		pos++
	}
	return start, pos, true
}

// compareTokensASCII 按纯 ASCII 空白符（SP/HT/LF/CR/VT/FF）拆分词元逐一比对，
// 不将全角空格 U+3000 或 U+00A0 等 Unicode 空白误判为分隔符（ISSUE-035）。
func compareTokensASCII(a, b []byte) bool {
	posA, posB := 0, 0
	for {
		startA, endA, okA := nextASCIIToken(a, posA)
		startB, endB, okB := nextASCIIToken(b, posB)
		if okA != okB {
			return false
		}
		if !okA {
			return true
		}
		if !bytes.Equal(a[startA:endA], b[startB:endB]) {
			return false
		}
		posA = endA
		posB = endB
	}
}

// SandboxConfig 配置沙箱适配器（对应 ISSUE-001、ISSUE-002）。
type SandboxConfig struct {
	Mode       string // "isolate" 或 "process"
	BoxIDBase  int    // ISOLATE_BOX_ID_BASE，默认 0（合法区间 0..900）
	SlotCount  int    // WORKER_SLOTS，用于预分配不冲突的专属 boxID 池
	Env        string // APP_ENV：仅 dev/development/local/test 允许 process 模式
	IsolateBin string // 可选，默认 "isolate"（用于测试桩或自定义路径）
}

// IsolateSandboxAdapter 支持多语言（CPP17/C11/PY3/JAVA17）编译与受限执行：
// 生产模式（isolate）统一通过 isolate --cg 隔离编译与运行全部 4 种语言且缺失即 Fail-Closed；
// 本地开发模式（process）采用进程组强杀、输出上限与管道 2s 宽限防死锁。
type IsolateSandboxAdapter struct {
	boxIDBase        int
	mode             string
	isolateBin       string
	customIsolateBin bool
	boxPool          chan int
	pipeGraceTimeout time.Duration
	activeMu         sync.Mutex
	activePID        map[string]int
	seq              atomic.Uint64
}

// NewSandboxAdapter 校验沙箱安全配置并创建适配器：
// 非 dev 环境禁止 process 模式；isolate 模式缺失可执行文件时 Fail-Closed 拒绝启动（ISSUE-001）。
func NewSandboxAdapter(cfg SandboxConfig) (*IsolateSandboxAdapter, error) {
	mode := strings.ToLower(strings.TrimSpace(cfg.Mode))
	if mode == "" {
		if isDevEnv(cfg.Env) {
			mode = "process"
		} else {
			mode = "isolate"
		}
	}
	if mode != "isolate" && mode != "process" {
		return nil, fmt.Errorf("unsupported sandbox mode %q (expected isolate or process)", mode)
	}
	if mode == "process" && !isDevEnv(cfg.Env) {
		return nil, fmt.Errorf("sandbox mode %q is forbidden in non-dev environment %q: isolate is required (fail-closed)", mode, cfg.Env)
	}
	if cfg.BoxIDBase < 0 || cfg.BoxIDBase > 900 {
		return nil, fmt.Errorf("invalid ISOLATE_BOX_ID_BASE=%d (must be in range 0..900)", cfg.BoxIDBase)
	}

	customBin := strings.TrimSpace(cfg.IsolateBin) != ""
	isolateBin := strings.TrimSpace(cfg.IsolateBin)
	if isolateBin == "" {
		isolateBin = "isolate"
	}

	if mode == "isolate" {
		if !customBin && runtime.GOOS != "linux" {
			return nil, fmt.Errorf("isolate sandbox requires linux host (current GOOS=%s)", runtime.GOOS)
		}
		if _, err := exec.LookPath(isolateBin); err != nil {
			return nil, fmt.Errorf("isolate binary %q not available (fail-closed): %w", isolateBin, err)
		}
	}

	return newIsolateSandboxAdapterInternal(cfg.BoxIDBase, mode, cfg.SlotCount, isolateBin, customBin), nil
}

// NewIsolateSandboxAdapter 使用默认 process 模式创建沙箱适配器（本地测试兼容入口）。
func NewIsolateSandboxAdapter(boxIDBase int) *IsolateSandboxAdapter {
	return NewIsolateSandboxAdapterWithMode(boxIDBase, "process")
}

// NewIsolateSandboxAdapterWithMode 使用显式指定的运行模式（process 或 isolate）创建沙箱适配器。
func NewIsolateSandboxAdapterWithMode(boxIDBase int, mode string) *IsolateSandboxAdapter {
	normalized := strings.ToLower(strings.TrimSpace(mode))
	if normalized == "" {
		normalized = "process"
	}
	if boxIDBase < 0 {
		boxIDBase = 0
	}
	return newIsolateSandboxAdapterInternal(boxIDBase, normalized, 16, "isolate", false)
}

func newIsolateSandboxAdapterInternal(boxIDBase int, mode string, slotCount int, isolateBin string, customBin bool) *IsolateSandboxAdapter {
	poolSize := slotCount * 2
	if poolSize < 16 {
		poolSize = 16
	}
	if boxIDBase+poolSize > 1000 {
		poolSize = 1000 - boxIDBase
		if poolSize < 1 {
			poolSize = 1
		}
	}
	pool := make(chan int, poolSize)
	for i := 0; i < poolSize; i++ {
		pool <- boxIDBase + i
	}
	return &IsolateSandboxAdapter{
		boxIDBase:        boxIDBase,
		mode:             mode,
		isolateBin:       isolateBin,
		customIsolateBin: customBin,
		boxPool:          pool,
		pipeGraceTimeout: defaultPipeGraceTimeout,
		activePID:        make(map[string]int),
	}
}

func isDevEnv(env string) bool {
	switch strings.ToLower(strings.TrimSpace(env)) {
	case "dev", "development", "local", "test":
		return true
	default:
		return false
	}
}

const (
	compileTimeout          = 15 * time.Second
	compileOutputCapBytes   = 64 * 1024
	maxCompileLogBytes      = 60000 // 严格 ≤60000 字节，避免超出 MySQL TEXT(65535) 上限（ISSUE-013）
	defaultPipeGraceTimeout = 2 * time.Second
	isolateCompileMemKB     = 786432 // 768 MiB：兼顾 javac/g++ 编译与 cgroup 内存封顶
	isolateCompileFsizeKB   = 65536  // 64 MiB 编译产物及临时文件上限
	javaRSSOverheadKB       = 96 * 1024
	sigXFSZNumber           = uint16(25)
	prefixPython            = "python3:"
	prefixJava              = "java:"
)

// limitedBuffer 有界字节缓冲区，防止编译输出无限膨胀打爆 Worker 内存（ISSUE-002）。
type limitedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func newLimitedBuffer(limit int) *limitedBuffer {
	return &limitedBuffer{limit: limit}
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit <= 0 {
		return b.buf.Write(p)
	}
	remain := b.limit - b.buf.Len()
	if remain > 0 {
		if len(p) <= remain {
			_, _ = b.buf.Write(p)
		} else {
			_, _ = b.buf.Write(p[:remain])
			b.truncated = true
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	// 返回 len(p) 避免触发编译器提前 SIGPIPE，同时内存中仅保留上限内字节。
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Compile 按语言编译源码并返回可执行产物引用及脱敏后的编译日志（≤60000 字节合法 UTF-8）。
// 在 isolate 模式下，所有语言编译均在 isolate --cg 沙箱内执行且缺失二进制时 Fail-Closed（ISSUE-001）。
func (a *IsolateSandboxAdapter) Compile(ctx context.Context, workDir string, language protocol.Language, sourceCode string, envDigest string) (*CompileResult, error) {
	if !protocol.IsSupportedLanguage(language) {
		return &CompileResult{InfraFailure: true, InfraCode: "UNSUPPORTED_LANGUAGE"}, nil
	}
	if ctx.Err() != nil {
		return &CompileResult{InfraFailure: true, InfraCode: "WORKER_CONTEXT_CANCELED"}, ctx.Err()
	}
	if a.mode == "isolate" {
		return a.compileWithIsolate(ctx, workDir, language, sourceCode)
	}
	return a.compileWithProcessGroup(ctx, workDir, language, sourceCode, envDigest)
}

func (a *IsolateSandboxAdapter) compileWithProcessGroup(ctx context.Context, workDir string, language protocol.Language, sourceCode string, _ string) (*CompileResult, error) {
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
		cmd = exec.Command("g++", "-std=c++17", "-O2", "-pipe", "-fmax-errors=5", srcPath, "-o", binPath)
		artifactRef = binPath

	case protocol.LangC11:
		srcPath := filepath.Join(workDir, "main.c")
		binPath := filepath.Join(workDir, "main")
		if err := os.WriteFile(srcPath, []byte(sourceCode), 0o600); err != nil {
			return &CompileResult{InfraFailure: true, InfraCode: "SANDBOX_PREP_ERROR"}, err
		}
		cmd = exec.Command("gcc", "-std=c11", "-O2", "-pipe", "-fmax-errors=5", srcPath, "-o", binPath)
		artifactRef = binPath

	case protocol.LangPY3:
		srcPath := filepath.Join(workDir, "main.py")
		if err := os.WriteFile(srcPath, []byte(sourceCode), 0o600); err != nil {
			return &CompileResult{InfraFailure: true, InfraCode: "SANDBOX_PREP_ERROR"}, err
		}
		cmd = exec.Command("python3", "-m", "py_compile", srcPath)
		artifactRef = prefixPython + srcPath

	case protocol.LangJAVA17:
		srcPath := filepath.Join(workDir, "Main.java")
		if err := os.WriteFile(srcPath, []byte(sourceCode), 0o600); err != nil {
			return &CompileResult{InfraFailure: true, InfraCode: "SANDBOX_PREP_ERROR"}, err
		}
		cmd = exec.Command("javac", "-J-Xmx512m", "-encoding", "UTF-8", "-d", workDir, srcPath)
		artifactRef = prefixJava + workDir
	}

	cmd.Dir = workDir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	pipeR, pipeW, err := os.Pipe()
	if err != nil {
		return &CompileResult{InfraFailure: true, InfraCode: "SANDBOX_IO_ERROR"}, err
	}
	cmd.Stdout = pipeW
	cmd.Stderr = pipeW

	if err := cmd.Start(); err != nil {
		_ = pipeR.Close()
		_ = pipeW.Close()
		if errors.Is(err, exec.ErrNotFound) {
			return &CompileResult{InfraFailure: true, InfraCode: "COMPILER_UNAVAILABLE"}, err
		}
		return &CompileResult{InfraFailure: true, InfraCode: "COMPILE_START_ERROR"}, err
	}
	_ = pipeW.Close()

	killGroup := newProcessGroupKiller(cmd)
	defer killGroup()

	outBuf := newLimitedBuffer(compileOutputCapBytes)
	copyDone := make(chan struct{})
	go func() {
		defer close(copyDone)
		_, _ = io.Copy(outBuf, pipeR)
	}()

	waitErr, timedOut, waitHung := waitCommandWithGrace(compCtx, cmd, killGroup, a.graceTimeout())
	pipeHung := drainCopyWithGrace(copyDone, pipeR, a.graceTimeout())
	_ = pipeR.Close()

	logStr := sanitizeCompileLog(outBuf.String(), workDir)

	if ctx.Err() != nil {
		return &CompileResult{InfraFailure: true, InfraCode: "WORKER_CONTEXT_CANCELED", CompileLog: logStr}, ctx.Err()
	}
	if timedOut || compCtx.Err() != nil {
		return &CompileResult{InfraFailure: true, InfraCode: "COMPILE_TIMEOUT", CompileLog: logStr}, context.DeadlineExceeded
	}
	if waitHung || pipeHung {
		return &CompileResult{InfraFailure: true, InfraCode: "COMPILE_WAIT_TIMEOUT", CompileLog: logStr}, errors.New("compile process wait timed out")
	}
	if waitErr != nil {
		return &CompileResult{Succeeded: false, CompileLog: logStr}, nil
	}
	return &CompileResult{
		BinaryPath: artifactRef,
		Succeeded:  true,
		CompileLog: logStr,
	}, nil
}

func (a *IsolateSandboxAdapter) compileWithIsolate(ctx context.Context, workDir string, language protocol.Language, sourceCode string) (*CompileResult, error) {
	if err := a.ensureIsolateAvailable(); err != nil {
		return &CompileResult{InfraFailure: true, InfraCode: "ISOLATE_UNAVAILABLE"}, err
	}

	boxID, err := a.acquireBoxID(ctx)
	if err != nil {
		return &CompileResult{InfraFailure: true, InfraCode: "WORKER_CONTEXT_CANCELED"}, err
	}
	defer a.releaseBoxID(boxID)

	boxStr := strconv.Itoa(boxID)
	metaPath := filepath.Join(workDir, "compile.isolate.meta")

	initOut, err := exec.CommandContext(ctx, a.isolateBin, "--cg", "-b", boxStr, "--init").CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return &CompileResult{InfraFailure: true, InfraCode: "WORKER_CONTEXT_CANCELED"}, ctx.Err()
		}
		return &CompileResult{InfraFailure: true, InfraCode: "ISOLATE_INIT_FAILED"}, fmt.Errorf("isolate init: %w (%s)", err, string(initOut))
	}
	defer func() {
		_ = exec.Command(a.isolateBin, "--cg", "-b", boxStr, "--cleanup").Run()
	}()

	boxRoot := strings.TrimSpace(string(initOut))
	boxDir := filepath.Join(boxRoot, "box")

	var srcName string
	var compilerCmd []string
	switch language {
	case protocol.LangCPP17:
		srcName = "main.cpp"
		compilerCmd = []string{"/usr/bin/g++", "-std=c++17", "-O2", "-pipe", "-fmax-errors=5", "main.cpp", "-o", "main"}
	case protocol.LangC11:
		srcName = "main.c"
		compilerCmd = []string{"/usr/bin/gcc", "-std=c11", "-O2", "-pipe", "-fmax-errors=5", "main.c", "-o", "main"}
	case protocol.LangPY3:
		srcName = "main.py"
		compilerCmd = []string{"/usr/bin/python3", "-m", "py_compile", "main.py"}
	case protocol.LangJAVA17:
		srcName = "Main.java"
		compilerCmd = []string{"/usr/bin/javac", "-J-Xmx512m", "-encoding", "UTF-8", "-d", ".", "Main.java"}
	}

	if err := os.WriteFile(filepath.Join(boxDir, srcName), []byte(sourceCode), 0o644); err != nil {
		return &CompileResult{InfraFailure: true, InfraCode: "ISOLATE_PREP_FAILED"}, err
	}

	compCtx, cancel := context.WithTimeout(ctx, compileTimeout+5*time.Second)
	defer cancel()

	args := []string{
		"--cg", "-b", boxStr,
		"--processes=64",
		fmt.Sprintf("--time=%.3f", compileTimeout.Seconds()),
		fmt.Sprintf("--wall-time=%.3f", (compileTimeout + 2*time.Second).Seconds()),
		"--cg-mem=" + strconv.Itoa(isolateCompileMemKB),
		"--fsize=" + strconv.Itoa(isolateCompileFsizeKB),
		"--env=PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"--env=LANG=C.UTF-8",
		"--env=HOME=/box",
		"--meta=" + metaPath,
		"--stdout=compile.log",
		"--stderr-to-stdout",
		"--run", "--",
	}
	args = append(args, compilerCmd...)

	_ = exec.CommandContext(compCtx, a.isolateBin, args...).Run()

	if ctx.Err() != nil {
		return &CompileResult{InfraFailure: true, InfraCode: "WORKER_CONTEXT_CANCELED"}, ctx.Err()
	}

	meta, err := readAndValidateIsolateMeta(metaPath)
	if err != nil {
		return &CompileResult{InfraFailure: true, InfraCode: "ISOLATE_META_MISSING"}, err
	}

	rawLog := readFileBounded(filepath.Join(boxDir, "compile.log"), compileOutputCapBytes)
	logStr := sanitizeCompileLog(rawLog, workDir, boxDir, "/box")

	if meta["status"] == "XX" {
		return &CompileResult{InfraFailure: true, InfraCode: "ISOLATE_INTERNAL_ERROR", CompileLog: logStr}, errors.New("isolate internal error during compile")
	}
	if meta["status"] == "TO" || compCtx.Err() != nil {
		return &CompileResult{InfraFailure: true, InfraCode: "COMPILE_TIMEOUT", CompileLog: logStr}, context.DeadlineExceeded
	}
	if meta["cg-oom-killed"] == "1" {
		return &CompileResult{Succeeded: false, CompileLog: sanitizeCompileLog(logStr+"\ncompile memory limit exceeded", workDir, boxDir, "/box")}, nil
	}
	exitCode, hasExit := parseOptionalInt(meta["exitcode"])
	if meta["status"] != "" || !hasExit || exitCode != 0 {
		return &CompileResult{Succeeded: false, CompileLog: logStr}, nil
	}

	artifactRef, err := extractCompiledArtifact(language, boxDir, workDir)
	if err != nil {
		return &CompileResult{InfraFailure: true, InfraCode: "ISOLATE_COPY_FAILED", CompileLog: logStr}, err
	}
	return &CompileResult{
		BinaryPath: artifactRef,
		Succeeded:  true,
		CompileLog: logStr,
	}, nil
}

func extractCompiledArtifact(language protocol.Language, boxDir, workDir string) (string, error) {
	switch language {
	case protocol.LangCPP17, protocol.LangC11:
		dst := filepath.Join(workDir, "main")
		if err := copyFile(filepath.Join(boxDir, "main"), dst, 0o755); err != nil {
			return "", err
		}
		return dst, nil
	case protocol.LangPY3:
		dst := filepath.Join(workDir, "main.py")
		if err := copyFile(filepath.Join(boxDir, "main.py"), dst, 0o600); err != nil {
			return "", err
		}
		return prefixPython + dst, nil
	case protocol.LangJAVA17:
		entries, err := os.ReadDir(boxDir)
		if err != nil {
			return "", err
		}
		copied := 0
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".class") {
				continue
			}
			if err := copyFile(filepath.Join(boxDir, e.Name()), filepath.Join(workDir, e.Name()), 0o644); err != nil {
				return "", err
			}
			copied++
		}
		if copied == 0 {
			return "", errors.New("javac produced no .class files")
		}
		return prefixJava + workDir, nil
	default:
		return "", fmt.Errorf("unsupported language: %s", language)
	}
}

// limitedFileWriter 写入 stdout 文件并在超出 outputLimitBytes 时立即触发 OLE 中断回调。
type limitedFileWriter struct {
	f        *os.File
	limit    int64
	written  int64
	exceeded atomic.Bool
	onExceed func()
}

func (w *limitedFileWriter) Write(p []byte) (int, error) {
	if w.limit <= 0 {
		return w.f.Write(p)
	}
	if w.written+int64(len(p)) > w.limit {
		remain := w.limit - w.written
		if remain > 0 {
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
// 在 isolate 模式下，CPP17/C11/PY3/JAVA17 全部经由 isolate --cg 执行，严禁静默降级至 process（ISSUE-001）。
func (a *IsolateSandboxAdapter) Run(ctx context.Context, workDir string, binaryPath string, inputPath string, limits protocol.ExecutionLimits) (*RunResult, error) {
	if ctx.Err() != nil {
		return &RunResult{InfraFailure: true, InfraCode: "WORKER_CONTEXT_CANCELED"}, ctx.Err()
	}
	if a.mode == "isolate" {
		return a.runWithIsolate(ctx, workDir, binaryPath, inputPath, limits)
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

	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return &RunResult{InfraFailure: true, InfraCode: "SANDBOX_IO_ERROR"}, err
	}
	defer devNull.Close()

	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		return &RunResult{InfraFailure: true, InfraCode: "SANDBOX_IO_ERROR"}, err
	}

	runCtx, cancel := context.WithTimeout(ctx, computeWallLimit(limits))
	defer cancel()

	cmd := buildRunCommand(workDir, binaryPath, limits)
	cmd.Stdin = inFile
	cmd.Stdout = stdoutW
	// stderr 直接定向至 /dev/null 文件描述符，不额外创建 Go 管道。
	cmd.Stderr = devNull

	execID := fmt.Sprintf("exec-%d", a.seq.Add(1))
	killGroup := newProcessGroupKiller(cmd)

	var closeROnce sync.Once
	closeStdoutR := func() {
		closeROnce.Do(func() {
			_ = stdoutR.Close()
		})
	}
	defer closeStdoutR()

	limWriter := &limitedFileWriter{
		f:     outFile,
		limit: resolveOutputLimit(limits),
		onExceed: func() {
			killGroup()
			closeStdoutR()
		},
	}

	start := time.Now()
	if err := cmd.Start(); err != nil {
		_ = stdoutW.Close()
		if errors.Is(err, exec.ErrNotFound) {
			return &RunResult{InfraFailure: true, InfraCode: "RUNTIME_UNAVAILABLE"}, err
		}
		return &RunResult{InfraFailure: true, InfraCode: "SANDBOX_EXEC_ERROR"}, err
	}
	// 父进程立即关闭写端，以便子进程退出后读端收到 EOF。
	_ = stdoutW.Close()

	copyDone := make(chan struct{})
	go func() {
		defer close(copyDone)
		_, _ = io.Copy(limWriter, stdoutR)
	}()

	a.trackActivePID(execID, cmd.Process.Pid)
	defer func() {
		a.untrackActivePID(execID)
		killGroup()
	}()

	waitErr, timedOut, waitHung := waitCommandWithGrace(runCtx, cmd, killGroup, a.graceTimeout())
	pipeHung := drainCopyWithGrace(copyDone, stdoutR, a.graceTimeout())
	closeStdoutR()

	// ISSUE-011：父上下文取消（Worker SIGTERM / Watchdog / 心跳失联）必须上报 InfraFailure，严禁误判学生 TLE！
	if ctx.Err() != nil {
		return &RunResult{
			ExecutionID:  execID,
			InfraFailure: true,
			InfraCode:    "WORKER_CONTEXT_CANCELED",
		}, ctx.Err()
	}

	wallMS := uint32(time.Since(start).Milliseconds())
	cpuMS, memKB := extractResourceUsage(cmd.ProcessState)
	hitOLE := limWriter.exceeded.Load()
	effectiveMemLimitKB := effectiveMemoryLimitKB(binaryPath, limits.MemoryLimitKB)
	hitMLE := effectiveMemLimitKB > 0 && memKB > effectiveMemLimitKB
	hitTLE := timedOut || (limits.TimeLimitMS > 0 && cpuMS > limits.TimeLimitMS) || (limits.WallLimitMS > 0 && wallMS > limits.WallLimitMS)

	// 若未触发 OLE/TLE/MLE 且进程/管道在宽限期后仍未退出（例如脱离进程组的孤儿进程持有 stdout），
	// 返回 InfraFailure 并立即释放槽位防永久死锁（ISSUE-002）。
	if waitHung && !hitOLE && !hitTLE && !hitMLE {
		return &RunResult{
			ExecutionID:  execID,
			InfraFailure: true,
			InfraCode:    "SANDBOX_WAIT_TIMEOUT",
		}, errors.New("sandbox child wait timed out after kill grace period")
	}
	if pipeHung && !hitOLE && !hitTLE && !hitMLE {
		return &RunResult{
			ExecutionID:  execID,
			InfraFailure: true,
			InfraCode:    "SANDBOX_PIPE_TIMEOUT",
		}, errors.New("sandbox stdout pipe did not close within grace period")
	}

	res := &RunResult{
		ExecutionID: execID,
		OutputPath:  outPath,
		CPUMS:       cpuMS,
		WallMS:      wallMS,
		MemoryKB:    memKB,
		HitOLE:      hitOLE,
		HitMLE:      hitMLE,
		HitTLE:      hitTLE,
	}
	return populateRunExitStatus(res, waitErr)
}

func (a *IsolateSandboxAdapter) graceTimeout() time.Duration {
	if a.pipeGraceTimeout > 0 {
		return a.pipeGraceTimeout
	}
	return defaultPipeGraceTimeout
}

func (a *IsolateSandboxAdapter) ensureIsolateAvailable() error {
	if !a.customIsolateBin && runtime.GOOS != "linux" {
		return fmt.Errorf("isolate sandbox requires linux host (current GOOS=%s)", runtime.GOOS)
	}
	if _, err := exec.LookPath(a.isolateBin); err != nil {
		return fmt.Errorf("isolate binary %q not available: %w", a.isolateBin, err)
	}
	return nil
}

func (a *IsolateSandboxAdapter) acquireBoxID(ctx context.Context) (int, error) {
	select {
	case id := <-a.boxPool:
		return id, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func (a *IsolateSandboxAdapter) releaseBoxID(id int) {
	a.boxPool <- id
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

// javaMemoryPolicy 为 Java 17 设定堆上限与 JVM 堆外基线补偿，避免 64 MiB 题目因 JVM 固定 RSS 开销误报 MLE（ISSUE-035）。
func javaMemoryPolicy(memoryLimitKB uint32) (heapMB uint32, effectiveLimitKB uint32) {
	if memoryLimitKB == 0 {
		return 64, 0
	}
	heapMB = memoryLimitKB / 1024
	if heapMB < 32 {
		heapMB = 32
	}
	return heapMB, memoryLimitKB + javaRSSOverheadKB
}

func effectiveMemoryLimitKB(binaryPath string, memoryLimitKB uint32) uint32 {
	if memoryLimitKB == 0 {
		return 0
	}
	if strings.HasPrefix(binaryPath, prefixJava) {
		_, eff := javaMemoryPolicy(memoryLimitKB)
		return eff
	}
	return memoryLimitKB
}

func buildRunCommand(workDir, binaryPath string, limits protocol.ExecutionLimits) *exec.Cmd {
	var cmd *exec.Cmd
	switch {
	case strings.HasPrefix(binaryPath, prefixPython):
		script := strings.TrimPrefix(binaryPath, prefixPython)
		cmd = exec.Command("python3", "-I", script)
	case strings.HasPrefix(binaryPath, prefixJava):
		classDir := strings.TrimPrefix(binaryPath, prefixJava)
		heapMB, _ := javaMemoryPolicy(limits.MemoryLimitKB)
		cmd = exec.Command(
			"java",
			fmt.Sprintf("-Xmx%dm", heapMB),
			"-XX:+UseSerialGC",
			"-XX:MaxMetaspaceSize=64m",
			"-XX:ReservedCodeCacheSize=32m",
			"-cp", classDir,
			"Main",
		)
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

// waitCommandWithGrace 等待子进程结束；若上下文超时/取消，则强杀整个进程组并最多等待 grace 宽限期，防止永久阻塞（ISSUE-002）。
func waitCommandWithGrace(runCtx context.Context, cmd *exec.Cmd, killGroup func(), grace time.Duration) (waitErr error, timedOut bool, hung bool) {
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()
	select {
	case err := <-waitDone:
		return err, false, false
	case <-runCtx.Done():
		killGroup()
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case err := <-waitDone:
			return err, true, false
		case <-timer.C:
			return runCtx.Err(), true, true
		}
	}
}

func drainCopyWithGrace(copyDone <-chan struct{}, pipeR *os.File, grace time.Duration) bool {
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-copyDone:
		return false
	case <-timer.C:
		_ = pipeR.Close()
		<-copyDone
		return true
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
			if sig == uint16(syscall.SIGXFSZ) || sig == sigXFSZNumber {
				res.HitOLE = true
			}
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

// runWithIsolate 适配 Linux 生产环境 isolate --cg 强隔离执行（覆盖 CPP17/C11/PY3/JAVA17，对应 ISSUE-001、ISSUE-002）。
func (a *IsolateSandboxAdapter) runWithIsolate(ctx context.Context, workDir string, binaryPath string, inputPath string, limits protocol.ExecutionLimits) (*RunResult, error) {
	if err := a.ensureIsolateAvailable(); err != nil {
		return &RunResult{InfraFailure: true, InfraCode: "ISOLATE_UNAVAILABLE"}, err
	}

	boxID, err := a.acquireBoxID(ctx)
	if err != nil {
		return &RunResult{InfraFailure: true, InfraCode: "WORKER_CONTEXT_CANCELED"}, err
	}
	defer a.releaseBoxID(boxID)

	boxStr := strconv.Itoa(boxID)
	metaPath := filepath.Join(workDir, "isolate.meta")
	outPath := filepath.Join(workDir, "stdout.out")

	initOut, err := exec.CommandContext(ctx, a.isolateBin, "--cg", "-b", boxStr, "--init").CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return &RunResult{InfraFailure: true, InfraCode: "WORKER_CONTEXT_CANCELED"}, ctx.Err()
		}
		return &RunResult{InfraFailure: true, InfraCode: "ISOLATE_INIT_FAILED"}, fmt.Errorf("isolate init: %w (%s)", err, string(initOut))
	}
	defer func() {
		// 沙箱清理属 best-effort 收尾，避免覆盖主运行返回结果。
		_ = exec.Command(a.isolateBin, "--cg", "-b", boxStr, "--cleanup").Run()
	}()

	boxDir := filepath.Join(strings.TrimSpace(string(initOut)), "box")
	runCmd, processes, effMemKB, err := stageIsolateRunArtifacts(boxDir, binaryPath, limits)
	if err != nil {
		return &RunResult{InfraFailure: true, InfraCode: "ISOLATE_COPY_FAILED"}, err
	}

	// 将单个测试点输入以只读权限复制到沙箱根内相对路径 stdin.in（ISSUE-002）。
	if err := copyFile(inputPath, filepath.Join(boxDir, "stdin.in"), 0o444); err != nil {
		return &RunResult{InfraFailure: true, InfraCode: "ISOLATE_COPY_FAILED"}, err
	}

	timeSec := fmt.Sprintf("%.3f", float64(limits.TimeLimitMS)/1000.0)
	if limits.TimeLimitMS == 0 {
		timeSec = "1.000"
	}
	wallDur := computeWallLimit(limits)
	wallSec := fmt.Sprintf("%.3f", wallDur.Seconds())
	outputLimit := resolveOutputLimit(limits)
	fsizeKB := strconv.FormatInt((outputLimit+1023)/1024, 10)

	args := []string{
		"--cg", "-b", boxStr,
		"--processes=" + strconv.Itoa(processes),
		"--time=" + timeSec,
		"--wall-time=" + wallSec,
		"--fsize=" + fsizeKB,
		"--env=PATH=/usr/bin:/bin:/usr/local/bin",
		"--env=LANG=C.UTF-8",
		"--meta=" + metaPath,
		"--stdin=stdin.in",
		"--stdout=stdout.out",
		"--stderr=/dev/null",
	}
	if effMemKB > 0 {
		args = append(args, "--cg-mem="+strconv.Itoa(int(effMemKB)))
	}
	args = append(args, "--run", "--")
	args = append(args, runCmd...)

	// 留出 2s 余量让 isolate 完成 meta 落盘；若父 ctx 取消则立即中止。
	runCtx, cancel := context.WithTimeout(ctx, wallDur+2*time.Second)
	defer cancel()

	// isolate 在用户程序非零退出、超时或超内存时均返回非 0，真实结果由后续 meta 文件严格解析。
	_ = exec.CommandContext(runCtx, a.isolateBin, args...).Run()

	// ISSUE-011：父上下文取消时严禁误判学生 TLE。
	if ctx.Err() != nil {
		return &RunResult{
			ExecutionID:  "isolate-" + boxStr,
			InfraFailure: true,
			InfraCode:    "WORKER_CONTEXT_CANCELED",
		}, ctx.Err()
	}

	meta, err := readAndValidateIsolateMeta(metaPath)
	if err != nil {
		return &RunResult{
			ExecutionID:  "isolate-" + boxStr,
			InfraFailure: true,
			InfraCode:    "ISOLATE_META_MISSING",
		}, err
	}

	// 在 defer cleanup 删除 boxDir 前，严格使用 Lstat + O_NOFOLLOW 校验 stdout.out 为普通文件再拷贝，
	// 防止恶意代码在可写 /box 内构造符号链接诱导可信 Worker 跨沙箱读取宿主机/容器敏感文件（SEC 复审修复）。
	boxStdout := filepath.Join(boxDir, "stdout.out")
	var outSize int64
	if st, statErr := os.Lstat(boxStdout); statErr == nil {
		if !st.Mode().IsRegular() {
			return &RunResult{
				ExecutionID:  "isolate-" + boxStr,
				InfraFailure: true,
				InfraCode:    "SANDBOX_SYMLINK_REJECTED",
			}, fmt.Errorf("refusing non-regular sandbox stdout (mode=%s)", st.Mode())
		}
		outSize = st.Size()
		if copyErr := copyFileBounded(boxStdout, outPath, outputLimit+1); copyErr != nil {
			code := "ISOLATE_COPY_FAILED"
			if errors.Is(copyErr, errNonRegularFile) {
				code = "SANDBOX_SYMLINK_REJECTED"
			}
			return &RunResult{
				ExecutionID:  "isolate-" + boxStr,
				InfraFailure: true,
				InfraCode:    code,
			}, copyErr
		}
	} else if os.IsNotExist(statErr) {
		// 若程序未产生输出文件，创建空文件以便统一比对。
		if wErr := os.WriteFile(outPath, nil, 0o600); wErr != nil {
			return &RunResult{
				ExecutionID:  "isolate-" + boxStr,
				InfraFailure: true,
				InfraCode:    "SANDBOX_IO_ERROR",
			}, wErr
		}
	} else {
		return &RunResult{
			ExecutionID:  "isolate-" + boxStr,
			InfraFailure: true,
			InfraCode:    "ISOLATE_COPY_FAILED",
		}, statErr
	}

	res := classifyIsolateMeta("isolate-"+boxStr, outPath, meta, outSize, limits, effMemKB)
	return res, nil
}

func stageIsolateRunArtifacts(boxDir, binaryPath string, limits protocol.ExecutionLimits) (cmd []string, processes int, effMemKB uint32, err error) {
	effMemKB = effectiveMemoryLimitKB(binaryPath, limits.MemoryLimitKB)
	switch {
	case strings.HasPrefix(binaryPath, prefixPython):
		script := strings.TrimPrefix(binaryPath, prefixPython)
		if err := copyFile(script, filepath.Join(boxDir, "main.py"), 0o644); err != nil {
			return nil, 0, 0, err
		}
		return []string{"/usr/bin/python3", "-I", "main.py"}, 16, effMemKB, nil

	case strings.HasPrefix(binaryPath, prefixJava):
		classDir := strings.TrimPrefix(binaryPath, prefixJava)
		entries, err := os.ReadDir(classDir)
		if err != nil {
			return nil, 0, 0, err
		}
		copied := 0
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".class") {
				continue
			}
			if err := copyFile(filepath.Join(classDir, e.Name()), filepath.Join(boxDir, e.Name()), 0o644); err != nil {
				return nil, 0, 0, err
			}
			copied++
		}
		if copied == 0 {
			return nil, 0, 0, errors.New("no .class files found for java execution")
		}
		heapMB, _ := javaMemoryPolicy(limits.MemoryLimitKB)
		return []string{
			"/usr/bin/java",
			fmt.Sprintf("-Xmx%dm", heapMB),
			"-XX:+UseSerialGC",
			"-XX:MaxMetaspaceSize=64m",
			"-XX:ReservedCodeCacheSize=32m",
			"-cp", ".",
			"Main",
		}, 64, effMemKB, nil

	default:
		if err := copyFile(binaryPath, filepath.Join(boxDir, "main"), 0o755); err != nil {
			return nil, 0, 0, err
		}
		return []string{"./main"}, 16, effMemKB, nil
	}
}

// readAndValidateIsolateMeta 严格解析 isolate.meta：文件缺失、为空或缺少核心指标一律 Fail-Closed 返回 error（ISSUE-002）。
func readAndValidateIsolateMeta(path string) (map[string]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read isolate meta: %w", err)
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return nil, errors.New("isolate meta file is empty")
	}
	out := make(map[string]string)
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if k, v, ok := strings.Cut(line, ":"); ok {
			out[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("isolate meta contains no key-value entries")
	}
	// isolate 正常/异常结束均至少会输出 exitcode、exitsig、status 或 time-wall 之一。
	_, hasExit := out["exitcode"]
	_, hasSig := out["exitsig"]
	_, hasStatus := out["status"]
	_, hasWall := out["time-wall"]
	if !hasExit && !hasSig && !hasStatus && !hasWall {
		return nil, errors.New("isolate meta missing required execution fields")
	}
	return out, nil
}

// classifyIsolateMeta 将解析后的 isolate.meta 映射为标准化 RunResult（含 SIGXFSZ -> OLE、XX -> InfraFailure）。
func classifyIsolateMeta(execID, outPath string, meta map[string]string, outSize int64, limits protocol.ExecutionLimits, effectiveMemLimitKB uint32) *RunResult {
	res := &RunResult{
		ExecutionID: execID,
		OutputPath:  outPath,
	}
	if v, err := strconv.ParseFloat(meta["time"], 64); err == nil && v >= 0 {
		res.CPUMS = uint32(v * 1000)
	}
	if v, err := strconv.ParseFloat(meta["time-wall"], 64); err == nil && v >= 0 {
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
		if res.ExitCode == 0 {
			res.ExitCode = 128 + v
		}
	}
	if meta["status"] == "XX" {
		res.InfraFailure = true
		res.InfraCode = "ISOLATE_INTERNAL_ERROR"
		return res
	}
	if meta["cg-oom-killed"] == "1" || (effectiveMemLimitKB > 0 && res.MemoryKB > effectiveMemLimitKB) {
		res.HitMLE = true
	}
	// SIGXFSZ（信号 25）由 --fsize 触发，必须归类为 OLE 而非 RE（ISSUE-002）。
	if res.TermSignal != nil && (*res.TermSignal == uint16(syscall.SIGXFSZ) || *res.TermSignal == sigXFSZNumber) {
		res.HitOLE = true
	}
	if limits.OutputLimitBytes > 0 && outSize > int64(limits.OutputLimitBytes) {
		res.HitOLE = true
	}
	if meta["status"] == "TO" || (limits.TimeLimitMS > 0 && res.CPUMS > limits.TimeLimitMS) || (limits.WallLimitMS > 0 && res.WallMS > limits.WallLimitMS) {
		res.HitTLE = true
	}
	return res
}

func parseOptionalInt(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	return v, true
}

var errNonRegularFile = errors.New("non-regular file rejected")

// openRegularFileNoFollow 使用 Lstat + O_NOFOLLOW + f.Stat 三重校验仅打开普通文件，杜绝符号链接/FIFO/设备文件跨沙箱读取。
func openRegularFileNoFollow(path string) (*os.File, os.FileInfo, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%w: %s (mode=%s)", errNonRegularFile, filepath.Base(path), st.Mode())
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, nil, fmt.Errorf("%w: %s", errNonRegularFile, filepath.Base(path))
		}
		return nil, nil, err
	}
	fst, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !fst.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%w: %s (mode=%s)", errNonRegularFile, filepath.Base(path), fst.Mode())
	}
	return f, fst, nil
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, _, err := openRegularFileNoFollow(src)
	if err != nil {
		return err
	}
	defer in.Close()
	_ = os.Remove(dst)
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func copyFileBounded(src, dst string, maxBytes int64) error {
	in, _, err := openRegularFileNoFollow(src)
	if err != nil {
		return err
	}
	defer in.Close()
	_ = os.Remove(dst)
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, io.LimitReader(in, maxBytes)); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func readFileBounded(path string, maxBytes int64) string {
	f, _, err := openRegularFileNoFollow(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return ""
	}
	return string(b)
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

// truncateUTF8Bytes 按合法 UTF-8 字符边界安全截断至 ≤maxBytes 字节，防止多字节字符腰斩导致 MySQL 500（ISSUE-013）。
func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	// 先确保整体为合法 UTF-8，避免原字符串本身携带非法字节序列。
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "\uFFFD")
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func sanitizeCompileLog(raw string, stripDirs ...string) string {
	cleaned := raw
	for _, dir := range stripDirs {
		if dir == "" {
			continue
		}
		cleaned = strings.ReplaceAll(cleaned, dir+"/", "")
		cleaned = strings.ReplaceAll(cleaned, dir, "")
	}
	return truncateUTF8Bytes(cleaned, maxCompileLogBytes)
}
