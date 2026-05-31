package pricing

import "testing"

// The lock key hash itself is not user-facing, but two important properties
// hold: same tuple → same key; different tuples → different keys (with
// overwhelming probability). These pure-function tests don't require a DB.

func TestAdvisoryLockKey_Stable(t *testing.T) {
	k1 := advisoryLockKey("anthropic", "claude-sonnet-4-6", "")
	k2 := advisoryLockKey("anthropic", "claude-sonnet-4-6", "")
	if k1 != k2 {
		t.Errorf("same tuple → different keys: %d vs %d", k1, k2)
	}
}

func TestAdvisoryLockKey_DistinguishesProvider(t *testing.T) {
	k1 := advisoryLockKey("anthropic", "claude-sonnet-4-6", "")
	k2 := advisoryLockKey("openai", "claude-sonnet-4-6", "")
	if k1 == k2 {
		t.Errorf("different providers collided on key %d", k1)
	}
}

func TestAdvisoryLockKey_DistinguishesModel(t *testing.T) {
	k1 := advisoryLockKey("anthropic", "claude-sonnet-4-6", "")
	k2 := advisoryLockKey("anthropic", "claude-opus-4-7", "")
	if k1 == k2 {
		t.Errorf("different models collided on key %d", k1)
	}
}

func TestAdvisoryLockKey_DistinguishesCustomer(t *testing.T) {
	k1 := advisoryLockKey("anthropic", "claude-sonnet-4-6", "")
	k2 := advisoryLockKey("anthropic", "claude-sonnet-4-6", "acme-corp")
	if k1 == k2 {
		t.Errorf("default vs customer-specific collided on key %d", k1)
	}
}

func TestCustomerIDOrEmpty(t *testing.T) {
	if customerIDOrEmpty(nil) != "" {
		t.Errorf("nil should yield empty string")
	}
	s := "acme"
	if customerIDOrEmpty(&s) != "acme" {
		t.Errorf("pointer to acme should yield acme")
	}
}
