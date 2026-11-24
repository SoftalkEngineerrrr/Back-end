package exam

import (
	"testing"
	"time"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

func TestExamEffectiveStateAndWindow(t *testing.T) {
	startAt := time.Date(2026, 11, 24, 2, 0, 0, 0, time.UTC)
	endAt := startAt.Add(2 * time.Hour)

	tests := []struct {
		name       string
		state      protocol.ExamState
		dbNow      time.Time
		wantState  protocol.ExamState
		wantOpen   bool
		wantCancel bool
	}{
		{name: "DRAFT", state: protocol.ExamDraft, dbNow: startAt.Add(time.Minute), wantState: protocol.ExamDraft, wantOpen: false, wantCancel: true},
		{name: "before start", state: protocol.ExamScheduled, dbNow: startAt.Add(-time.Second), wantState: protocol.ExamScheduled, wantOpen: false, wantCancel: true},
		{name: "at start", state: protocol.ExamScheduled, dbNow: startAt, wantState: protocol.ExamRunning, wantOpen: true, wantCancel: false},
		{name: "before end", state: protocol.ExamScheduled, dbNow: endAt.Add(-time.Nanosecond), wantState: protocol.ExamRunning, wantOpen: true, wantCancel: false},
		{name: "at end", state: protocol.ExamScheduled, dbNow: endAt, wantState: protocol.ExamGrading, wantOpen: false, wantCancel: false},
		{name: "CLOSED", state: protocol.ExamClosed, dbNow: endAt.Add(time.Hour), wantState: protocol.ExamClosed, wantOpen: false, wantCancel: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := Exam{State: tc.state, StartAt: startAt, EndAt: endAt}
			if got := e.EffectiveState(tc.dbNow); got != tc.wantState {
				t.Fatalf("EffectiveState() = %v, want %v", got, tc.wantState)
			}
			if got := e.IsSubmissionWindowOpen(tc.dbNow); got != tc.wantOpen {
				t.Fatalf("IsSubmissionWindowOpen() = %v, want %v", got, tc.wantOpen)
			}
			if got := e.CanCancel(tc.dbNow); got != tc.wantCancel {
				t.Fatalf("CanCancel() = %v, want %v", got, tc.wantCancel)
			}
		})
	}
}

func TestValidateExamSchedule(t *testing.T) {
	base := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	if err := ValidateExamSchedule(base, base.Add(8*time.Hour)); err != nil {
		t.Fatalf("8h exam should be valid, got %v", err)
	}
	if err := ValidateExamSchedule(base, base.Add(8*time.Hour+time.Second)); err == nil {
		t.Fatal(">8h exam should fail")
	}
	if err := ValidateExamSchedule(base, base); err == nil {
		t.Fatal("zero-length exam should fail")
	}
}

func TestScoreCentsAndComputeTotalByRecord(t *testing.T) {
	records := []ExamRecord{{ID: 101, UserID: 1}, {ID: 102, UserID: 2}}
	items := []PaperItem{
		{ID: 1, Ordinal: 1, FullScore: "0.10"},
		{ID: 2, Ordinal: 2, FullScore: "0.20"},
		{ID: 3, Ordinal: 3, FullScore: "99.70"},
	}
	accepted := []AcceptedRecordItem{
		{ExamRecordID: 101, PaperItemID: 1},
		{ExamRecordID: 101, PaperItemID: 2},
	}
	totals := computeTotalByRecord(records, items, accepted)
	if totals[101] != "0.30" {
		t.Fatalf("record 101 total = %q, want 0.30", totals[101])
	}
	if totals[102] != "0.00" {
		t.Fatalf("record 102 total = %q, want 0.00", totals[102])
	}
}
