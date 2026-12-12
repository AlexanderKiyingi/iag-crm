package store

import (
	"errors"
	"testing"
	"time"
)

func TestParseCommissionPeriod(t *testing.T) {
	start, end, err := ParseCommissionPeriod("2026-12")
	if err != nil || !start.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) ||
		!end.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("2026-12: %v %v %v", start, end, err)
	}
	if s, e, err := ParseCommissionPeriod(" "); err != nil || !s.IsZero() || !e.IsZero() {
		t.Fatalf("blank period should mean all time: %v %v %v", s, e, err)
	}
	for _, bad := range []string{"2026-13", "2026-Q4", "12-2026", "2026-1-01"} {
		if _, _, err := ParseCommissionPeriod(bad); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%q: want ErrInvalidInput, got %v", bad, err)
		}
	}
}

func TestPlanFields(t *testing.T) {
	var p CommissionPlan
	err := planFields(&p, map[string]any{
		"name": " Q1 ", "rate_pct": "2.5", "owner_id": " ann@x ", "currency": "ugx",
		"effective_from": "2026-01-01", "effective_to": "2026-03-31T12:00:00Z",
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "Q1" || p.RatePct != 2.5 || *p.OwnerID != "ann@x" || *p.Currency != "UGX" ||
		p.EffectiveFrom != "2026-01-01" || *p.EffectiveTo != "2026-03-31" || !p.Active {
		t.Fatalf("parsed: %+v", p)
	}
	// PATCH: null / "" clear the optional fields; absent keys are untouched.
	if err := planFields(&p, map[string]any{"owner_id": nil, "currency": "", "effective_to": nil}, false); err != nil {
		t.Fatal(err)
	}
	if p.OwnerID != nil || p.Currency != nil || p.EffectiveTo != nil || p.Name != "Q1" || p.RatePct != 2.5 {
		t.Fatalf("patched: %+v", p)
	}
	for _, body := range []map[string]any{
		{"rate_pct": -1},
		{"rate_pct": "abc"},
		{"name": ""},
		{"owner_id": 7},
		{"active": "yes"},
		{"effective_from": nil},
		{"effective_to": "2025-12-31"}, // before effective_from
	} {
		q := p
		if err := planFields(&q, body, false); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%v: want ErrInvalidInput, got %v", body, err)
		}
	}
}
