package exam

import "testing"

func TestParseScoreCents(t *testing.T) {
	tests := []struct {
		raw  string
		want int64
	}{
		{"0", 0},
		{"0.00", 0},
		{"40", 4000},
		{"40.5", 4050},
		{"40.25", 4025},
		{" 33.339 ", 3333},
		{"100.00", 10000},
		{"-12.50", -1250},
		{"-0.50", -50},
		{"-0.05", -5},
		{"invalid", 0},
		{"10.xx", 0},
	}

	for _, tc := range tests {
		if got := parseScoreCents(tc.raw); got != tc.want {
			t.Errorf("parseScoreCents(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}
}

func TestFormatCents(t *testing.T) {
	tests := []struct {
		cents int64
		want  string
	}{
		{0, "0.00"},
		{5, "0.05"},
		{100, "1.00"},
		{4050, "40.50"},
		{10000, "100.00"},
		{-1250, "-12.50"},
		{-50, "-0.50"},
	}

	for _, tc := range tests {
		if got := formatCents(tc.cents); got != tc.want {
			t.Errorf("formatCents(%d) = %q, want %q", tc.cents, got, tc.want)
		}
	}
}

func TestComputeTotalByRecord(t *testing.T) {
	records := []ExamRecord{
		{ID: 1, UserID: 101},
		{ID: 2, UserID: 102},
		{ID: 3, UserID: 103},
	}
	items := []PaperItem{
		{ID: 10, Ordinal: 1, FullScore: "33.33"},
		{ID: 20, Ordinal: 2, FullScore: "66.67"},
	}
	accepted := []AcceptedRecordItem{
		// 学生 101 两题均 AC，且第 1 题重复出现 AC 不得重复计分（BR-15）
		{ExamRecordID: 1, PaperItemID: 10},
		{ExamRecordID: 1, PaperItemID: 10},
		{ExamRecordID: 1, PaperItemID: 20},
		// 学生 102 仅第 1 题 AC
		{ExamRecordID: 2, PaperItemID: 10},
		// 学生 103 无 AC
	}

	totals := computeTotalByRecord(records, items, accepted)
	if got := totals[1]; got != "100.00" {
		t.Errorf("record 1 total = %q, want 100.00", got)
	}
	if got := totals[2]; got != "33.33" {
		t.Errorf("record 2 total = %q, want 33.33", got)
	}
	if got := totals[3]; got != "0.00" {
		t.Errorf("record 3 total = %q, want 0.00", got)
	}
}
