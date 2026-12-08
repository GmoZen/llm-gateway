package main

import (
	"testing"
	"time"
)

func TestTokenLimiter(t *testing.T) {
	// 60 tokens/minute = 1 token/second, with a clock we move by hand.
	limiter := newTokenLimiter(60)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	limiter.now = func() time.Time { return now }

	if ok, _ := limiter.allow("a"); !ok {
		t.Fatal("a new key should start with a full budget")
	}

	// Overspend: 60 available, 100 used, so the balance is -40.
	limiter.charge("a", 100)

	ok, wait := limiter.allow("a")
	if ok {
		t.Fatal("key should be blocked after overspending")
	}
	if wait != 41*time.Second {
		t.Errorf("wait = %v, want 41s (40 tokens to recover, plus 1)", wait)
	}

	if ok, _ := limiter.allow("b"); !ok {
		t.Error("other keys should be unaffected")
	}

	now = now.Add(40 * time.Second) // balance back to exactly 0: still blocked
	if ok, _ := limiter.allow("a"); ok {
		t.Error("key should still be blocked at a zero balance")
	}

	now = now.Add(time.Second)
	if ok, _ := limiter.allow("a"); !ok {
		t.Error("key should be allowed once the balance is positive again")
	}

	now = now.Add(time.Hour) // refill never exceeds capacity
	limiter.charge("a", 60)
	if ok, _ := limiter.allow("a"); ok {
		t.Error("budget should cap at one minute's worth (60), not keep growing")
	}
}
