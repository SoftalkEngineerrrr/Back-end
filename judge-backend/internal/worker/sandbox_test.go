package worker

import (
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
		{name: "EXACT CRLF->LF", mode: protocol.CheckerExact, actual: "a\r\nb\r\n", expected: "a\nb\n", want: true},
		{name: "EXACT trailing space", mode: protocol.CheckerExact, actual: "a \n", expected: "a\n", want: false},
		{name: "TOKENS ignore whitespace", mode: protocol.CheckerTokens, actual: "  1\t\t2 \r\n 3 ", expected: "1 2 3\n", want: true},
		{name: "TOKENS mismatch", mode: protocol.CheckerTokens, actual: "1 3 2", expected: "1 2 3", want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := checker.Compare(strings.NewReader(tc.actual), strings.NewReader(tc.expected), tc.mode)
			if err != nil {
				t.Fatalf("Compare() err = %v", err)
			}
			if got != tc.want {
				t.Fatalf("Compare() = %v, want %v", got, tc.want)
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
		{name: "MLE highest", res: RunResult{HitMLE: true, HitOLE: true, HitTLE: true, ExitCode: 1}, want: protocol.VerdictMLE},
		{name: "OLE second", res: RunResult{HitOLE: true, HitTLE: true, ExitCode: 1}, want: protocol.VerdictOLE},
		{name: "TLE third", res: RunResult{HitTLE: true, ExitCode: 1}, want: protocol.VerdictTLE},
		{name: "RE fourth", res: RunResult{TermSignal: &sig, ExitCode: 0}, want: protocol.VerdictRE},
		{name: "AC", res: RunResult{ExitCode: 0}, want: protocol.VerdictAC},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyRunVerdict(&tc.res); got != tc.want {
				t.Fatalf("classifyRunVerdict() = %v, want %v", got, tc.want)
			}
		})
	}
}
