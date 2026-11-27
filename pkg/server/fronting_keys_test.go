package server

import (
	"strings"
	"testing"

	"github.com/tsunami-protocol/tsunami/pkg/fronting"
	"github.com/tsunami-protocol/tsunami/pkg/protocol"
)

// fronting must use a single HMAC key. Adding every user password would make
// unauthenticated verification cost O(users) HMACs and widen the fronting
// credential to every account. Multi-user deployments without an explicit
// secret must fail fast instead of silently breaking users 2..N.
func TestBuildFrontingKeysUsesSingleKey(t *testing.T) {
	users := []*protocol.UserInfo{
		{Name: "alice", Password: "alice-password"},
		{Name: "bob", Password: "bob-password"},
	}
	keys, err := buildFrontingKeys(Config{
		Fronting: fronting.Config{Enabled: true, Secret: "shared-fronting-secret"},
		Users:    users,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 1 {
		t.Fatalf("explicit secret: got %d keys, want 1", len(keys))
	}
	if keys[0] != fronting.KeyFromSecret("shared-fronting-secret") {
		t.Fatal("explicit secret key mismatch")
	}

	// Single-user deployment may omit fronting.secret for backward compatibility.
	keys, err = buildFrontingKeys(Config{
		Fronting: fronting.Config{Enabled: true},
		Users:    users[:1],
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 1 {
		t.Fatalf("single-user password fallback: got %d keys, want 1", len(keys))
	}
	if keys[0] != fronting.KeyFromSecret("alice-password") {
		t.Fatal("single-user password fallback key mismatch")
	}

	// Multi-user deployment without fronting.secret must fail fast.
	if _, err := buildFrontingKeys(Config{
		Fronting: fronting.Config{Enabled: true},
		Users:    users,
	}); err == nil || !strings.Contains(err.Error(), "fronting_secret is required") {
		t.Fatalf("multi-user without secret: got err=%v, want fronting_secret is required error", err)
	}
}
