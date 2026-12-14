package handlers

import (
	"testing"

	"github.com/iag/crm/backend/internal/events"
)

func TestAccountLifecycleEvent(t *testing.T) {
	for _, c := range []struct{ from, to, want string }{
		{"active", "inactive", events.TypeAccountDeactivated},
		{"risk", " Inactive ", events.TypeAccountDeactivated},
		{"inactive", "active", events.TypeAccountReactivated},
		{"inactive", "inactive", ""},
		{"active", "nurture", ""},
	} {
		if got := accountLifecycleEvent(c.from, c.to); got != c.want {
			t.Errorf("%q→%q: got %q, want %q", c.from, c.to, got, c.want)
		}
	}
}
