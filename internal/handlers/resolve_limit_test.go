package handlers

import (
	"testing"
	"time"
)

// A caller who misses resolveMissLimit numbers in a window is refused until
// the window passes; other callers are not affected.
func TestResolveMissLimit(t *testing.T) {
	now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	m := &missCounter{now: func() time.Time { return now }, seen: map[string]*missWindow{}}
	for i := 1; i < resolveMissLimit; i++ {
		if m.miss("a@x") {
			t.Fatalf("miss %d reported the limit early", i)
		}
	}
	if m.blocked("a@x") {
		t.Fatal("blocked before the limit")
	}
	if !m.miss("a@x") {
		t.Fatal("the limit-reaching miss was not reported")
	}
	if !m.blocked("a@x") {
		t.Fatal("not blocked at the limit")
	}
	if m.blocked("b@x") {
		t.Fatal("another caller was blocked")
	}
	now = now.Add(resolveMissWindow)
	if m.blocked("a@x") {
		t.Fatal("still blocked after the window")
	}
	m.miss("b@x")
	if _, ok := m.seen["a@x"]; ok {
		t.Fatal("expired window was not dropped")
	}
}
