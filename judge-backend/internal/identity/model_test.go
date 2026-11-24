package identity

import (
	"testing"
	"time"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

func TestNormalizeUsername(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{name: "lowercase and trim", input: "  Alice_01  ", want: "alice_01"},
		{name: "mixed case", input: "Bob.Admin", want: "bob.admin"},
		{name: "tabs and newlines", input: "\t\nCharlie\r\n", want: "charlie"},
		{name: "whitespace only", input: "   \t ", want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := NormalizeUsername(tc.input); got != tc.want {
				t.Fatalf("NormalizeUsername(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestUserAndSessionValidity(t *testing.T) {
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	revoked := now.Add(-time.Minute)

	uActive := User{Status: protocol.UserStatusActive}
	uDisabled := User{Status: protocol.UserStatusDisabled}
	if !uActive.IsActive() {
		t.Fatal("expected active user IsActive() == true")
	}
	if uDisabled.IsActive() {
		t.Fatal("expected disabled user IsActive() == false")
	}

	tests := []struct {
		name string
		sess Session
		want bool
	}{
		{name: "valid session", sess: Session{ExpiresAt: now.Add(time.Hour)}, want: true},
		{name: "expired session", sess: Session{ExpiresAt: now.Add(-time.Second)}, want: false},
		{name: "revoked session", sess: Session{ExpiresAt: now.Add(time.Hour), RevokedAt: &revoked}, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.sess.IsValid(now); got != tc.want {
				t.Fatalf("IsValid() = %v, want %v", got, tc.want)
			}
		})
	}
}
