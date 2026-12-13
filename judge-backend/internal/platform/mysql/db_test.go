package mysql

import (
	"strings"
	"testing"
)

func TestNormalizeDSN_EnforcesPoolIsolationAndFoundRows(t *testing.T) {
	raw := "root:secret@tcp(127.0.0.1:3306)/oj_platform?charset=utf8mb4"
	got, err := NormalizeDSN(raw)
	if err != nil {
		t.Fatalf("NormalizeDSN failed: %v", err)
	}
	for _, want := range []string{
		"clientFoundRows=true",
		"parseTime=true",
		"transaction_isolation=%27READ-COMMITTED%27",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("NormalizeDSN(%q) = %q, missing %q", raw, got, want)
		}
	}
	if _, err := NormalizeDSN(":::invalid:::"); err == nil {
		t.Fatal("expected error for malformed DSN")
	}
}
