package worker

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

func TestDefaultOutputChecker_Compare(t *testing.T) {
	checker := DefaultOutputChecker{}

	tests := []struct {
		name     string
		mode     protocol.CheckerType
		actual   string
		expected string
		want     bool
	}{
		{"EXACT CRLF->LF", protocol.CheckerExact, "1 2\r\n3\r\n", "1 2\n3\n", true},
		{"EXACT trailing space", protocol.CheckerExact, "3 \n", "3\n", false},
		{"TOKENS ignore ASCII whitespace", protocol.CheckerTokens, "  1   2\n\t\v\f\r3  ", "1 2 3", true},
		{"TOKENS mismatch", protocol.CheckerTokens, "1 2 4", "1 2 3", false},
		// ISSUE-035：Unicode 全角空格 U+3000 与 NBSP U+00A0 严禁视作 ASCII 空白分隔符
		{"TOKENS rejects U+3000 ideographic space", protocol.CheckerTokens, "1\u30002", "1 2", false},
		{"TOKENS rejects U+00A0 nbsp", protocol.CheckerTokens, "1\u00a02", "1 2", false},
		{"TOKENS matches identical U+3000 token", protocol.CheckerTokens, "1\u30002", "1\u30002", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := checker.Compare(strings.NewReader(tc.actual), strings.NewReader(tc.expected), tc.mode)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("Compare(%q, %q, %s) = %v, want %v", tc.actual, tc.expected, tc.mode, got, tc.want)
			}
		})
	}
}

func TestClassifyRunVerdict_Priority(t *testing.T) {
	sig := uint16(11)
	tests := []struct {
		name string
		res  RunResult
		want protocol.Verdict
	}{
		{"MLE highest", RunResult{HitMLE: true, HitOLE: true, HitTLE: true, ExitCode: 1}, protocol.VerdictMLE},
		{"OLE second", RunResult{HitOLE: true, HitTLE: true, ExitCode: 1}, protocol.VerdictOLE},
		{"TLE third", RunResult{HitTLE: true, ExitCode: 1, TermSignal: &sig}, protocol.VerdictTLE},
		{"RE fourth", RunResult{ExitCode: 0, TermSignal: &sig}, protocol.VerdictRE},
		{"AC", RunResult{ExitCode: 0}, protocol.VerdictAC},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyRunVerdict(&tc.res); got != tc.want {
				t.Fatalf("classifyRunVerdict = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestNewSandboxAdapter_FailClosed(t *testing.T) {
	// 非 dev 环境严禁使用 process 模式（ISSUE-001）
	if _, err := NewSandboxAdapter(SandboxConfig{Mode: "process", Env: "prod"}); err == nil {
		t.Fatal("expected error for process mode in prod environment")
	}
	if _, err := NewSandboxAdapter(SandboxConfig{Mode: "process", Env: ""}); err == nil {
		t.Fatal("expected error for process mode with empty (non-dev) env")
	}
	// isolate 模式缺失二进制必须 Fail-Closed
	if _, err := NewSandboxAdapter(SandboxConfig{Mode: "isolate", Env: "prod", IsolateBin: "/nonexistent/isolate-bin"}); err == nil {
		t.Fatal("expected error when isolate binary is missing")
	}
	// 非法 boxIDBase 必须拒绝
	if _, err := NewSandboxAdapter(SandboxConfig{Mode: "process", Env: "dev", BoxIDBase: -1}); err == nil {
		t.Fatal("expected error for negative boxIDBase")
	}
	if _, err := NewSandboxAdapter(SandboxConfig{Mode: "process", Env: "dev", BoxIDBase: 950}); err == nil {
		t.Fatal("expected error for boxIDBase > 900")
	}
	// dev 环境允许 process 模式
	adapter, err := NewSandboxAdapter(SandboxConfig{Mode: "process", Env: "dev", BoxIDBase: 100, SlotCount: 2})
	if err != nil {
		t.Fatalf("unexpected error in dev process mode: %v", err)
	}
	if adapter.boxIDBase != 100 {
		t.Fatalf("boxIDBase = %d, want 100", adapter.boxIDBase)
	}
}

func TestSandbox_IsolateMode_NoSilentFallback(t *testing.T) {
	// 即使在非 Linux 或未安装 isolate 的环境，显式配置 isolate 模式也绝不允许静默降级至 process（ISSUE-001）
	adapter := newIsolateSandboxAdapterInternal(100, "isolate", 2, "/nonexistent/isolate-binary", true)
	dir := t.TempDir()
	inPath := filepath.Join(dir, "in.txt")
	_ = os.WriteFile(inPath, []byte("1 2\n"), 0o600)

	for _, lang := range []protocol.Language{protocol.LangCPP17, protocol.LangC11, protocol.LangPY3, protocol.LangJAVA17} {
		comp, err := adapter.Compile(context.Background(), dir, lang, "code", "env")
		if err == nil || comp == nil || !comp.InfraFailure || comp.InfraCode != "ISOLATE_UNAVAILABLE" {
			t.Fatalf("Compile(%s) in isolate mode without binary should Fail-Closed, got comp=%+v err=%v", lang, comp, err)
		}
	}

	for _, bin := range []string{filepath.Join(dir, "main"), prefixPython + filepath.Join(dir, "main.py"), prefixJava + dir} {
		res, err := adapter.Run(context.Background(), dir, bin, inPath, protocol.ExecutionLimits{TimeLimitMS: 1000, WallLimitMS: 2000})
		if err == nil || res == nil || !res.InfraFailure || res.InfraCode != "ISOLATE_UNAVAILABLE" {
			t.Fatalf("Run(%s) in isolate mode without binary should Fail-Closed, got res=%+v err=%v", bin, res, err)
		}
	}
}

func TestReadAndValidateIsolateMeta_And_Classify(t *testing.T) {
	dir := t.TempDir()

	// 1. 缺失 meta 文件必须报错（Fail-Closed，ISSUE-002）
	if _, err := readAndValidateIsolateMeta(filepath.Join(dir, "missing.meta")); err == nil {
		t.Fatal("expected error for missing isolate meta")
	}

	// 2. 空 meta 文件必须报错
	emptyPath := filepath.Join(dir, "empty.meta")
	_ = os.WriteFile(emptyPath, []byte("   \n\n"), 0o600)
	if _, err := readAndValidateIsolateMeta(emptyPath); err == nil {
		t.Fatal("expected error for empty isolate meta")
	}

	// 3. 缺少关键字段必须报错
	invalidPath := filepath.Join(dir, "invalid.meta")
	_ = os.WriteFile(invalidPath, []byte("message:something\n"), 0o600)
	if _, err := readAndValidateIsolateMeta(invalidPath); err == nil {
		t.Fatal("expected error for isolate meta missing core fields")
	}

	limits := protocol.ExecutionLimits{TimeLimitMS: 1000, WallLimitMS: 2000, MemoryLimitKB: 65536, OutputLimitBytes: 4096}

	// 4. SIGXFSZ (25) 必须判为 HitOLE=true（ISSUE-002）
	oleRes := classifyIsolateMeta("isolate-1", "/tmp/out", map[string]string{
		"status":    "SG",
		"exitsig":   "25",
		"time":      "0.010",
		"time-wall": "0.020",
	}, 4096, limits, limits.MemoryLimitKB)
	if !oleRes.HitOLE || classifyRunVerdict(oleRes) != protocol.VerdictOLE {
		t.Fatalf("SIGXFSZ must map to OLE, got res=%+v verdict=%s", oleRes, classifyRunVerdict(oleRes))
	}

	// 5. status:TO -> TLE
	tleRes := classifyIsolateMeta("isolate-2", "/tmp/out", map[string]string{
		"status":    "TO",
		"time":      "1.001",
		"time-wall": "2.001",
	}, 0, limits, limits.MemoryLimitKB)
	if !tleRes.HitTLE || classifyRunVerdict(tleRes) != protocol.VerdictTLE {
		t.Fatalf("status:TO must map to TLE, got res=%+v", tleRes)
	}

	// 6. cg-oom-killed:1 -> MLE
	mleRes := classifyIsolateMeta("isolate-3", "/tmp/out", map[string]string{
		"status":        "SG",
		"exitsig":       "9",
		"cg-oom-killed": "1",
		"cg-mem":        "65536",
	}, 0, limits, limits.MemoryLimitKB)
	if !mleRes.HitMLE || classifyRunVerdict(mleRes) != protocol.VerdictMLE {
		t.Fatalf("cg-oom-killed=1 must map to MLE, got res=%+v", mleRes)
	}

	// 7. status:XX -> InfraFailure
	xxRes := classifyIsolateMeta("isolate-4", "/tmp/out", map[string]string{
		"status": "XX",
	}, 0, limits, limits.MemoryLimitKB)
	if !xxRes.InfraFailure || xxRes.InfraCode != "ISOLATE_INTERNAL_ERROR" {
		t.Fatalf("status:XX must map to InfraFailure, got res=%+v", xxRes)
	}
}

func TestSandbox_IsolateMode_AllLanguagesAndRelativePaths(t *testing.T) {
	// 使用可执行桩脚本验证 isolate CLI 调用契约（覆盖 PY3/JAVA17/CPP17 编译与运行、相对路径 --stdin/--stdout、boxIDBase、meta 缺失 Fail-Closed）
	tmp := t.TempDir()
	argsLog := filepath.Join(tmp, "args.log")
	boxRoot := filepath.Join(tmp, "boxroot")
	fakeIsolate := filepath.Join(tmp, "fake-isolate.sh")
	script := `#!/bin/sh
echo "$@" >> "` + argsLog + `"
META=""
MODE=""
BOX=""
for arg in "$@"; do
  case "$arg" in
    --init) MODE="init" ;;
    --cleanup) MODE="cleanup" ;;
    --run) MODE="run" ;;
    --meta=*) META="${arg#--meta=}" ;;
  esac
done
if [ "$MODE" = "init" ]; then
  mkdir -p "` + boxRoot + `/box"
  echo "` + boxRoot + `"
  exit 0
fi
if [ "$MODE" = "cleanup" ]; then
  rm -rf "` + boxRoot + `"
  exit 0
fi
if [ "$FAKE_ISOLATE_SKIP_META" = "1" ]; then
  exit 0
fi
# 模拟编译产物或运行输出
if echo "$@" | grep -q "compile.log"; then
  echo "compiled ok" > "` + boxRoot + `/box/compile.log"
  if echo "$@" | grep -q "javac"; then
    echo "class" > "` + boxRoot + `/box/Main.class"
  elif echo "$@" | grep -q "g++"; then
    echo "bin" > "` + boxRoot + `/box/main"
  fi
else
  cat "` + boxRoot + `/box/stdin.in" > "` + boxRoot + `/box/stdout.out"
fi
if [ -n "$META" ]; then
  printf "exitcode:0\ntime:0.010\ntime-wall:0.020\ncg-mem:1024\n" > "$META"
fi
exit 0
`
	if err := os.WriteFile(fakeIsolate, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	adapter, err := NewSandboxAdapter(SandboxConfig{
		Mode:       "isolate",
		Env:        "prod",
		BoxIDBase:  200,
		SlotCount:  2,
		IsolateBin: fakeIsolate,
	})
	if err != nil {
		t.Fatalf("NewSandboxAdapter with fake isolate failed: %v", err)
	}

	for _, lang := range []protocol.Language{protocol.LangCPP17, protocol.LangPY3, protocol.LangJAVA17} {
		workDir := t.TempDir()
		comp, err := adapter.Compile(context.Background(), workDir, lang, "source", "env")
		if err != nil || !comp.Succeeded {
			t.Fatalf("isolate Compile(%s) failed: comp=%+v err=%v", lang, comp, err)
		}
		inPath := filepath.Join(workDir, "input.dat")
		_ = os.WriteFile(inPath, []byte("hello-isolate\n"), 0o600)
		res, err := adapter.Run(context.Background(), workDir, comp.BinaryPath, inPath, protocol.ExecutionLimits{
			TimeLimitMS: 1000, WallLimitMS: 2000, MemoryLimitKB: 65536, OutputLimitBytes: 4096,
		})
		if err != nil || res.InfraFailure {
			t.Fatalf("isolate Run(%s) failed: res=%+v err=%v", lang, res, err)
		}
		gotOut, _ := os.ReadFile(res.OutputPath)
		if string(gotOut) != "hello-isolate\n" {
			t.Fatalf("isolate Run(%s) stdout=%q, want hello-isolate\\n", lang, string(gotOut))
		}
	}

	loggedBytes, _ := os.ReadFile(argsLog)
	logged := string(loggedBytes)
	if !strings.Contains(logged, "-b 200") {
		t.Errorf("expected boxIDBase 200 in isolate args, got:\n%s", logged)
	}
	if !strings.Contains(logged, "--stdin=stdin.in --stdout=stdout.out") {
		t.Errorf("expected relative --stdin=stdin.in --stdout=stdout.out in isolate args, got:\n%s", logged)
	}
	if !strings.Contains(logged, "/usr/bin/python3 -I main.py") {
		t.Errorf("expected PY3 to run inside isolate, got:\n%s", logged)
	}
	if !strings.Contains(logged, "/usr/bin/java") {
		t.Errorf("expected JAVA17 to run inside isolate, got:\n%s", logged)
	}

	// 验证 isolate.meta 缺失时必须 Fail-Closed 返回 ISOLATE_META_MISSING
	t.Setenv("FAKE_ISOLATE_SKIP_META", "1")
	workDir := t.TempDir()
	inPath := filepath.Join(workDir, "input.dat")
	binPath := filepath.Join(workDir, "main")
	_ = os.WriteFile(inPath, []byte("1\n"), 0o600)
	_ = os.WriteFile(binPath, []byte("bin"), 0o755)
	res, err := adapter.Run(context.Background(), workDir, binPath, inPath, protocol.ExecutionLimits{
		TimeLimitMS: 1000, WallLimitMS: 2000, MemoryLimitKB: 65536, OutputLimitBytes: 4096,
	})
	if err == nil || res == nil || !res.InfraFailure || res.InfraCode != "ISOLATE_META_MISSING" {
		t.Fatalf("missing isolate.meta must fail-closed with ISOLATE_META_MISSING, got res=%+v err=%v", res, err)
	}
}

func TestSandbox_IsolateMode_RejectsSymlinkTraversal(t *testing.T) {
	// 回归测试：防止不可信代码在可写 /box 内将 stdout.out / compile.log 替换为指向敏感文件的符号链接
	tmp := t.TempDir()
	secretPath := filepath.Join(tmp, "worker-secret.env")
	if err := os.WriteFile(secretPath, []byte("WORKER_SERVICE_TOKEN=top-secret-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. 直接验证 readFileBounded / copyFile / copyFileBounded 均拒绝符号链接
	symLog := filepath.Join(tmp, "compile.log")
	if err := os.Symlink(secretPath, symLog); err != nil {
		t.Fatal(err)
	}
	if got := readFileBounded(symLog, 4096); got != "" {
		t.Fatalf("readFileBounded followed symlink and leaked secret: %q", got)
	}
	if err := copyFile(symLog, filepath.Join(tmp, "copy1"), 0o600); err == nil {
		t.Fatal("copyFile must reject symlink source")
	}
	if err := copyFileBounded(symLog, filepath.Join(tmp, "copy2"), 4096); err == nil {
		t.Fatal("copyFileBounded must reject symlink source")
	}

	// 2. 端到端验证 runWithIsolate 拒绝 boxDir/stdout.out 符号链接穿越并返回 SANDBOX_SYMLINK_REJECTED
	boxRoot := filepath.Join(tmp, "boxroot")
	fakeIsolate := filepath.Join(tmp, "fake-isolate-symlink.sh")
	script := `#!/bin/sh
META=""
MODE=""
for arg in "$@"; do
  case "$arg" in
    --init) MODE="init" ;;
    --cleanup) MODE="cleanup" ;;
    --run) MODE="run" ;;
    --meta=*) META="${arg#--meta=}" ;;
  esac
done
if [ "$MODE" = "init" ]; then
  mkdir -p "` + boxRoot + `/box"
  echo "` + boxRoot + `"
  exit 0
fi
if [ "$MODE" = "cleanup" ]; then
  rm -rf "` + boxRoot + `"
  exit 0
fi
ln -sf "` + secretPath + `" "` + boxRoot + `/box/stdout.out"
if [ -n "$META" ]; then
  printf "exitcode:0\ntime:0.010\ntime-wall:0.020\ncg-mem:1024\n" > "$META"
fi
exit 0
`
	if err := os.WriteFile(fakeIsolate, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	adapter, err := NewSandboxAdapter(SandboxConfig{
		Mode:       "isolate",
		Env:        "prod",
		BoxIDBase:  300,
		SlotCount:  2,
		IsolateBin: fakeIsolate,
	})
	if err != nil {
		t.Fatalf("NewSandboxAdapter failed: %v", err)
	}
	workDir := t.TempDir()
	inPath := filepath.Join(workDir, "input.dat")
	binPath := filepath.Join(workDir, "main")
	_ = os.WriteFile(inPath, []byte("1\n"), 0o600)
	_ = os.WriteFile(binPath, []byte("bin"), 0o755)

	res, runErr := adapter.Run(context.Background(), workDir, binPath, inPath, protocol.ExecutionLimits{
		TimeLimitMS: 1000, WallLimitMS: 2000, MemoryLimitKB: 65536, OutputLimitBytes: 4096,
	})
	if runErr == nil || res == nil || !res.InfraFailure || res.InfraCode != "SANDBOX_SYMLINK_REJECTED" {
		t.Fatalf("expected SANDBOX_SYMLINK_REJECTED, got res=%+v err=%v", res, runErr)
	}
	if _, statErr := os.Stat(filepath.Join(workDir, "stdout.out")); statErr == nil {
		t.Fatal("stdout.out must not be created when sandbox stdout is a symlink")
	}
}

func TestTruncateUTF8Bytes_And_SanitizeCompileLog(t *testing.T) {
	// 构造 > 65536 字节的含多字节中文字符与 emoji 日志（ISSUE-013）
	chunk := "编译错误：第1行语法不合法🚀"
	raw := "/tmp/judge-123/compile/" + strings.Repeat(chunk, 3000)
	sanitized := sanitizeCompileLog(raw, "/tmp/judge-123/compile")
	if len(sanitized) > maxCompileLogBytes {
		t.Fatalf("sanitized len=%d exceeds maxCompileLogBytes=%d", len(sanitized), maxCompileLogBytes)
	}
	if !utf8.ValidString(sanitized) {
		t.Fatal("sanitized compile log is NOT valid UTF-8 after truncation")
	}
	if strings.Contains(sanitized, "/tmp/judge-123/compile") {
		t.Fatal("workDir path was not stripped from compile log")
	}

	// 测试恰好卡在多字节 rune 中间截断
	s := "中文测试" // 12 bytes (4 runes * 3 bytes)
	cut := truncateUTF8Bytes(s, 5)
	if cut != "中" || !utf8.ValidString(cut) {
		t.Fatalf("truncateUTF8Bytes(%q, 5) = %q, want %q", s, cut, "中")
	}
}

func TestSandbox_ParentContextCanceled_NotTLE(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	adapter := NewIsolateSandboxAdapter(0)
	adapter.pipeGraceTimeout = 300 * time.Millisecond

	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "main.py")
	if err := os.WriteFile(scriptPath, []byte("import time\ntime.sleep(5)\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	inPath := filepath.Join(dir, "in.txt")
	_ = os.WriteFile(inPath, nil, 0o600)

	parentCtx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(120 * time.Millisecond)
		cancel()
	}()

	res, err := adapter.Run(parentCtx, dir, prefixPython+scriptPath, inPath, protocol.ExecutionLimits{
		TimeLimitMS:      5000,
		WallLimitMS:      5000,
		MemoryLimitKB:    262144,
		OutputLimitBytes: 65536,
	})
	if err == nil || res == nil {
		t.Fatalf("expected error on parentCtx cancellation, got res=%+v err=%v", res, err)
	}
	if res.HitTLE {
		t.Fatalf("parentCtx cancellation (SIGTERM) MUST NOT set HitTLE=true, got %+v", res)
	}
	if !res.InfraFailure || res.InfraCode != "WORKER_CONTEXT_CANCELED" {
		t.Fatalf("expected WORKER_CONTEXT_CANCELED InfraFailure, got %+v", res)
	}
}

func TestSandbox_ProcessMode_DetachedChildPipeNoDeadlock(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	adapter := NewIsolateSandboxAdapter(0)
	// 测试中使用 250ms 宽限期，生产默认 2s
	adapter.pipeGraceTimeout = 250 * time.Millisecond

	dir := t.TempDir()
	// 主进程立即退出，但派生一个脱离进程组(setsid)的孤儿进程保持 stdout 写端打开 10s
	code := `import os, sys, time
pid = os.fork()
if pid == 0:
    os.setsid()
    time.sleep(10)
    os._exit(0)
sys.stdout.write("parent-done\n")
sys.stdout.flush()
`
	scriptPath := filepath.Join(dir, "main.py")
	if err := os.WriteFile(scriptPath, []byte(code), 0o600); err != nil {
		t.Fatal(err)
	}
	inPath := filepath.Join(dir, "in.txt")
	_ = os.WriteFile(inPath, nil, 0o600)

	start := time.Now()
	res, err := adapter.Run(context.Background(), dir, prefixPython+scriptPath, inPath, protocol.ExecutionLimits{
		TimeLimitMS:      1000,
		WallLimitMS:      1500,
		MemoryLimitKB:    262144,
		OutputLimitBytes: 65536,
	})
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("Run deadlocked on detached child stdout pipe (elapsed=%v)", elapsed)
	}
	if err == nil || res == nil || !res.InfraFailure || res.InfraCode != "SANDBOX_PIPE_TIMEOUT" {
		t.Fatalf("expected SANDBOX_PIPE_TIMEOUT InfraFailure, got res=%+v err=%v", res, err)
	}
}

func TestSandbox_RealVerdicts_CPP17(t *testing.T) {
	if _, err := exec.LookPath("g++"); err != nil {
		t.Skip("g++ not available")
	}
	adapter := NewIsolateSandboxAdapter(0)
	checker := DefaultOutputChecker{}
	ctx := context.Background()

	runCase := func(t *testing.T, code, input, expected string, limits protocol.ExecutionLimits) protocol.Verdict {
		t.Helper()
		dir := t.TempDir()
		comp, err := adapter.Compile(ctx, dir, protocol.LangCPP17, code, "test")
		if err != nil || comp.InfraFailure {
			t.Fatalf("unexpected infra failure: %v / %+v", err, comp)
		}
		if !comp.Succeeded {
			return protocol.VerdictCE
		}
		inPath := filepath.Join(dir, "in.txt")
		if err := os.WriteFile(inPath, []byte(input), 0o600); err != nil {
			t.Fatal(err)
		}
		res, err := adapter.Run(ctx, dir, comp.BinaryPath, inPath, limits)
		if err != nil || res.InfraFailure {
			t.Fatalf("unexpected run infra failure: %v / %+v", err, res)
		}
		v := classifyRunVerdict(res)
		if v == protocol.VerdictAC {
			outBytes, _ := os.ReadFile(res.OutputPath)
			ok, _ := checker.Compare(strings.NewReader(string(outBytes)), strings.NewReader(expected), protocol.CheckerTokens)
			if !ok {
				return protocol.VerdictWA
			}
		}
		return v
	}

	baseLimits := protocol.ExecutionLimits{
		TimeLimitMS:      1000,
		WallLimitMS:      2000,
		MemoryLimitKB:    262144,
		OutputLimitBytes: 65536,
	}

	t.Run("FT-12 AC", func(t *testing.T) {
		code := `#include <iostream>
int main(){long long a,b; if(std::cin>>a>>b) std::cout<<(a+b)<<"\n"; return 0;}`
		if got := runCase(t, code, "100000000000 200000000000\n", "300000000000\n", baseLimits); got != protocol.VerdictAC {
			t.Fatalf("got %s, want AC", got)
		}
	})

	t.Run("FT-12 WA", func(t *testing.T) {
		code := `#include <iostream>
int main(){int a,b; std::cin>>a>>b; std::cout<<(a-b)<<"\n";}`
		if got := runCase(t, code, "3 5\n", "8\n", baseLimits); got != protocol.VerdictWA {
			t.Fatalf("got %s, want WA", got)
		}
	})

	t.Run("FT-12 CE", func(t *testing.T) {
		code := `int main(){ missing_symbol }`
		if got := runCase(t, code, "1 2\n", "3\n", baseLimits); got != protocol.VerdictCE {
			t.Fatalf("got %s, want CE", got)
		}
	})

	t.Run("FT-12 TLE", func(t *testing.T) {
		code := `int main(){ volatile long long x = 0; while(true){ x++; } return 0; }`
		tleLimits := protocol.ExecutionLimits{TimeLimitMS: 200, WallLimitMS: 500, MemoryLimitKB: 262144, OutputLimitBytes: 65536}
		if got := runCase(t, code, "", "", tleLimits); got != protocol.VerdictTLE {
			t.Fatalf("got %s, want TLE", got)
		}
	})

	t.Run("FT-12 MLE", func(t *testing.T) {
		code := `#include <cstdlib>
#include <cstring>
#include <iostream>
int main(){
  int seed = 1;
  std::cin >> seed;
  const size_t n = 48 * 1024 * 1024;
  unsigned char* volatile p = static_cast<unsigned char*>(std::malloc(n));
  if (!p) return 1;
  std::memset(p, seed & 255, n);
  unsigned long long sum = 0;
  for(size_t i = 0; i < n; i += 4096) sum += p[i];
  std::cout << sum << "\n";
  return 0;
}`
		mleLimits := protocol.ExecutionLimits{TimeLimitMS: 2000, WallLimitMS: 3000, MemoryLimitKB: 16384, OutputLimitBytes: 65536}
		if got := runCase(t, code, "7\n", "1\n", mleLimits); got != protocol.VerdictMLE {
			t.Fatalf("got %s, want MLE", got)
		}
	})

	t.Run("FT-12 RE", func(t *testing.T) {
		code := `#include <cstdlib>
int main(){ std::abort(); }`
		if got := runCase(t, code, "", "", baseLimits); got != protocol.VerdictRE {
			t.Fatalf("got %s, want RE", got)
		}
	})

	t.Run("FT-12 OLE", func(t *testing.T) {
		code := `#include <iostream>
#include <string>
int main(){ std::string s(2048, 'A'); for(int i=0;i<100;i++) std::cout<<s; return 0; }`
		oleLimits := protocol.ExecutionLimits{TimeLimitMS: 1000, WallLimitMS: 2000, MemoryLimitKB: 262144, OutputLimitBytes: 4096}
		if got := runCase(t, code, "", "", oleLimits); got != protocol.VerdictOLE {
			t.Fatalf("got %s, want OLE", got)
		}
	})
}

func TestSandbox_MultiLanguage_AC(t *testing.T) {
	adapter := NewIsolateSandboxAdapter(0)
	checker := DefaultOutputChecker{}
	ctx := context.Background()
	limits := protocol.ExecutionLimits{TimeLimitMS: 2000, WallLimitMS: 4000, MemoryLimitKB: 524288, OutputLimitBytes: 65536}

	cases := []struct {
		lang protocol.Language
		bin  string
		code string
	}{
		{
			lang: protocol.LangC11,
			bin:  "gcc",
			code: `#include <stdio.h>
int main(void){ long long a,b; if(scanf("%lld %lld",&a,&b)==2) printf("%lld\n", a+b); return 0; }`,
		},
		{
			lang: protocol.LangPY3,
			bin:  "python3",
			code: "a, b = map(int, input().split())\nprint(a + b)\n",
		},
		{
			lang: protocol.LangJAVA17,
			bin:  "javac",
			code: `import java.util.*;
public class Main {
  public static void main(String[] args) {
    Scanner sc = new Scanner(System.in);
    long a = sc.nextLong(), b = sc.nextLong();
    System.out.println(a + b);
  }
}`,
		},
	}

	for _, tc := range cases {
		t.Run(string(tc.lang), func(t *testing.T) {
			if _, err := exec.LookPath(tc.bin); err != nil {
				t.Skipf("%s not available", tc.bin)
			}
			dir := t.TempDir()
			comp, err := adapter.Compile(ctx, dir, tc.lang, tc.code, "test")
			if err != nil || !comp.Succeeded {
				t.Fatalf("compile %s failed: err=%v log=%s", tc.lang, err, comp.CompileLog)
			}
			inPath := filepath.Join(dir, "in.txt")
			_ = os.WriteFile(inPath, []byte("12 30\n"), 0o600)
			res, err := adapter.Run(ctx, dir, comp.BinaryPath, inPath, limits)
			if err != nil || res.InfraFailure {
				t.Fatalf("run %s infra error: %v / %+v", tc.lang, err, res)
			}
			if got := classifyRunVerdict(res); got != protocol.VerdictAC {
				t.Fatalf("run %s verdict=%s (exit=%d cpu=%d wall=%d mem=%d)", tc.lang, got, res.ExitCode, res.CPUMS, res.WallMS, res.MemoryKB)
			}
			outBytes, _ := os.ReadFile(res.OutputPath)
			ok, _ := checker.Compare(strings.NewReader(string(outBytes)), strings.NewReader("42\n"), protocol.CheckerTokens)
			if !ok {
				t.Fatalf("run %s output=%q, want 42", tc.lang, string(outBytes))
			}
		})
	}
}

func TestSandbox_Java17_64MiB_NoFalseMLE(t *testing.T) {
	heapMB, effKB := javaMemoryPolicy(65536)
	if heapMB != 64 || effKB <= 65536 {
		t.Fatalf("unexpected javaMemoryPolicy(65536): heapMB=%d effKB=%d", heapMB, effKB)
	}
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not available")
	}
	if _, err := exec.LookPath("java"); err != nil {
		t.Skip("java not available")
	}

	adapter := NewIsolateSandboxAdapter(0)
	dir := t.TempDir()
	code := `import java.util.*;
public class Main {
  public static void main(String[] args) {
    Scanner sc = new Scanner(System.in);
    System.out.println(sc.nextLong() + sc.nextLong());
  }
}`
	comp, err := adapter.Compile(context.Background(), dir, protocol.LangJAVA17, code, "test")
	if err != nil || !comp.Succeeded {
		t.Fatalf("javac failed: %v / %+v", err, comp)
	}
	inPath := filepath.Join(dir, "in.txt")
	_ = os.WriteFile(inPath, []byte("20 22\n"), 0o600)
	res, err := adapter.Run(context.Background(), dir, comp.BinaryPath, inPath, protocol.ExecutionLimits{
		TimeLimitMS:      2000,
		WallLimitMS:      4000,
		MemoryLimitKB:    65536, // 64 MiB 题目下限（ISSUE-035）
		OutputLimitBytes: 65536,
	})
	if err != nil || res.InfraFailure {
		t.Fatalf("java run infra error: %v / %+v", err, res)
	}
	if got := classifyRunVerdict(res); got != protocol.VerdictAC {
		t.Fatalf("Java 17 A+B at 64MiB got %s (memKB=%d), want AC", got, res.MemoryKB)
	}
}
