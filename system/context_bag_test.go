package system

import (
	"context"
	"testing"
)

func TestContextBagReleaseReferenceCounting(t *testing.T) {
	bag := NewContextBag(context.Background())

	c1 := bag.Context("user-1")
	c2 := bag.Context("user-1")
	if c1 != c2 {
		t.Fatal("expected concurrent callers for the same key to share a context")
	}

	bag.Release("user-1", c1)
	if c1.Err() != nil {
		t.Fatal("expected shared context to remain active while another holder remains")
	}

	bag.Release("user-1", c2)
	if c1.Err() == nil {
		t.Fatal("expected context to be canceled once the last holder releases it")
	}

	bag.mu.Lock()
	remaining := len(bag.items)
	bag.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected empty items map after release, got %d", remaining)
	}
}

func TestContextBagStaleReleaseDoesNotAffectNewContext(t *testing.T) {
	bag := NewContextBag(context.Background())

	oldCtx := bag.Context("user-1")
	bag.Cancel("user-1")
	newCtx := bag.Context("user-1")

	bag.Release("user-1", oldCtx)
	if newCtx.Err() != nil {
		t.Fatal("releasing a canceled context must not cancel a newly issued context")
	}

	bag.Release("user-1", newCtx)
	if newCtx.Err() == nil {
		t.Fatal("expected new context to be canceled when released")
	}
}
