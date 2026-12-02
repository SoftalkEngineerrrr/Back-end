package worker

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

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
		{"TOKENS ignore whitespace", protocol.CheckerTokens, "  1   2\n\t3  ", "1 2 3", true},
		{"TOKENS mismatch", protocol.CheckerTokens, "1 2 4", "1 2 3", false},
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
