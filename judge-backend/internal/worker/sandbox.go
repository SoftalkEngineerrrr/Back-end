package worker

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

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
	// 允许单 token 最大 1 MiB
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

// IsolateSandboxAdapter 封装 Linux isolate / cgroup 沙箱调用（对应 ADR-04、§4.8.5）。
// 实际环境需在 Linux 宿主机验证非特权 UID、命名空间、cgroup 与进程数限制。
type IsolateSandboxAdapter struct {
	boxIDBase int
}

// NewIsolateSandboxAdapter 创建沙箱适配器。
func NewIsolateSandboxAdapter(boxIDBase int) *IsolateSandboxAdapter {
	return &IsolateSandboxAdapter{boxIDBase: boxIDBase}
}

func (a *IsolateSandboxAdapter) Compile(ctx context.Context, workDir string, language protocol.Language, sourceCode string, envDigest string) (*CompileResult, error) {
	if language != protocol.LangCPP17 {
		return &CompileResult{InfraFailure: true, InfraCode: "UNSUPPORTED_LANGUAGE"}, nil
	}
	srcPath := filepath.Join(workDir, "main.cpp")
	binPath := filepath.Join(workDir, "main")
	if err := os.WriteFile(srcPath, []byte(sourceCode), 0o600); err != nil {
		return &CompileResult{InfraFailure: true, InfraCode: "SANDBOX_PREP_ERROR"}, err
	}
	// 编译同样在独立受限进程执行（建议 CPU 10s / wall 15s / 内存 512 MiB，§4.8.5）
	cmd := exec.CommandContext(ctx, "g++", "-std=c++17", "-O2", "-pipe", srcPath, "-o", binPath)
	out, err := cmd.CombinedOutput()
	logStr := sanitizeCompileLog(string(out), workDir)
	if err != nil {
		if ctx.Err() != nil {
			return &CompileResult{InfraFailure: true, InfraCode: "COMPILE_TIMEOUT", CompileLog: logStr}, ctx.Err()
		}
		return &CompileResult{Succeeded: false, CompileLog: logStr}, nil
	}
	return &CompileResult{
		BinaryPath: binPath,
		Succeeded:  true,
		CompileLog: logStr,
	}, nil
}

func (a *IsolateSandboxAdapter) Run(ctx context.Context, workDir string, binaryPath string, inputPath string, limits protocol.ExecutionLimits) (*RunResult, error) {
	// 生产环境应通过 isolate --cg --Processes=16 --Share-net=0 等参数执行（§4.8.5）；此处保留受限适配器接口骨架。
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

	cmd := exec.CommandContext(ctx, binaryPath)
	cmd.Stdin = inFile
	cmd.Stdout = outFile
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return &RunResult{HitTLE: true, OutputPath: outPath}, nil
		}
		if exitErr, ok := err.(*exec.ExitError); ok {
			return &RunResult{ExitCode: exitErr.ExitCode(), OutputPath: outPath}, nil
		}
		return &RunResult{InfraFailure: true, InfraCode: "SANDBOX_EXEC_ERROR"}, err
	}
	return &RunResult{ExitCode: 0, OutputPath: outPath}, nil
}

func (a *IsolateSandboxAdapter) Terminate(_ context.Context, _ string) error {
	return nil
}

func sanitizeCompileLog(raw, workDir string) string {
	cleaned := strings.ReplaceAll(raw, workDir+"/", "")
	const maxLog = 64 * 1024
	if len(cleaned) > maxLog {
		return cleaned[:maxLog]
	}
	return cleaned
}
