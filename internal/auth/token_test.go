package auth

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestTokenIssueAndParse(t *testing.T) {
	manager, err := NewTokenManager(
		"01234567890123456789012345678901",
		15*time.Minute,
	)
	if err != nil {
		t.Fatal(err)
	}

	userID := uuid.New()
	raw, _, err := manager.Issue(userID, RoleCustomer)
	if err != nil {
		t.Fatal(err)
	}

	claims, err := manager.Parse(raw)
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}

	if claims.Subject != userID.String() {
		t.Fatalf("subject = %q, want %q", claims.Subject, userID)
	}
	if claims.Role != RoleCustomer {
		t.Fatalf("role = %q, want customer", claims.Role)
	}
}

func TestTokenRejectsWrongSecret(t *testing.T) {
	first, _ := NewTokenManager(
		"01234567890123456789012345678901",
		15*time.Minute,
	)
	second, _ := NewTokenManager(
		"abcdefghijklmnopqrstuvwxyz123456",
		15*time.Minute,
	)

	raw, _, err := first.Issue(uuid.New(), RoleCustomer)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := second.Parse(raw); err == nil {
		t.Fatal("expected token signed with another secret to fail")
	}
}

func TestTokenRejectsInvalidRole(t *testing.T) {
	manager, _ := NewTokenManager(
		"01234567890123456789012345678901",
		15*time.Minute,
	)

	if _, _, err := manager.Issue(uuid.New(), Role("superuser")); err == nil {
		t.Fatal("expected invalid role to be rejected")
	}
}
