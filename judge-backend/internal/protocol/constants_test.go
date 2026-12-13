package protocol

import (
	"testing"
	"unicode/utf8"
)

func TestTruncateUTF8Bytes_PreservesRuneBoundary(t *testing.T) {
	s := "中文测试ABC日志"
	// "中" = 3 bytes, "文" = 3 bytes -> maxBytes=5 must truncate to "中" (3 bytes), valid UTF-8
	got := TruncateUTF8Bytes(s, 5)
	if !utf8.ValidString(got) || len(got) > 5 || got != "中" {
		t.Fatalf("TruncateUTF8Bytes(%q, 5) = %q (len=%d, valid=%v)", s, got, len(got), utf8.ValidString(got))
	}
	// Exact length unchanged
	if full := TruncateUTF8Bytes(s, len(s)); full != s {
		t.Fatalf("exact length mismatch: %q vs %q", full, s)
	}
}
