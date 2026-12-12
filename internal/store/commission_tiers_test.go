package store

import (
	"errors"
	"testing"
)

func TestParseTiers(t *testing.T) {
	got, err := parseTiers([]any{
		map[string]any{"threshold_pct": 100.0, "rate_pct": 8.0},
		map[string]any{"threshold_pct": "0", "rate_pct": 2.0},
		map[string]any{"threshold_pct": 50.0, "rate_pct": 5.0},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []CommissionTier{{0, 2}, {50, 5}, {100, 8}}
	if len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("sorted tiers = %v, want %v", got, want)
	}
	if got, err := parseTiers(nil); err != nil || got == nil || len(got) != 0 {
		t.Errorf("null tiers = %v %v, want empty", got, err)
	}
	for name, bad := range map[string]any{
		"not array":      "lots",
		"not object":     []any{1.0},
		"dup threshold":  []any{map[string]any{"threshold_pct": 50.0, "rate_pct": 1.0}, map[string]any{"threshold_pct": 50.0, "rate_pct": 2.0}},
		"threshold>1000": []any{map[string]any{"threshold_pct": 1000.5, "rate_pct": 1.0}},
		"threshold<0":    []any{map[string]any{"threshold_pct": -1.0, "rate_pct": 1.0}},
		"rate>100":       []any{map[string]any{"threshold_pct": 10.0, "rate_pct": 100.1}},
		"rate missing":   []any{map[string]any{"threshold_pct": 10.0}},
		"unknown key":    []any{map[string]any{"threshold_pct": 10.0, "rate_pct": 1.0, "cap": 5.0}},
	} {
		if _, err := parseTiers(bad); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s: err = %v, want ErrInvalidInput", name, err)
		}
	}
	// The boundaries themselves are allowed.
	if _, err := parseTiers([]any{map[string]any{"threshold_pct": 1000.0, "rate_pct": 100.0}, map[string]any{"threshold_pct": 0.0, "rate_pct": 0.0}}); err != nil {
		t.Errorf("boundaries rejected: %v", err)
	}
}

func TestPickTier(t *testing.T) {
	tiers := []CommissionTier{{50, 5}, {100, 8}, {150, 10}}
	for _, c := range []struct {
		att    float64
		want   float64
		wantOK bool
	}{
		{0, 0, false}, {49.99, 0, false}, {50, 5, true}, {99.9, 5, true}, {100, 8, true}, {149, 8, true}, {400, 10, true},
	} {
		got, ok := pickTier(tiers, c.att)
		if ok != c.wantOK || (ok && got.RatePct != c.want) {
			t.Errorf("pickTier(%v) = %v %v, want %v %v", c.att, got, ok, c.want, c.wantOK)
		}
	}
	if _, ok := pickTier(nil, 500); ok {
		t.Error("no tiers matched")
	}
}
