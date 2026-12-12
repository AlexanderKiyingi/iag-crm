package store

import (
	"errors"
	"testing"
	"time"

	"github.com/iag/crm/backend/internal/models"
)

func TestDeriveForecastCategory(t *testing.T) {
	for _, c := range []struct {
		stage string
		prob  int
		want  string
	}{
		{models.DealStageWon, 10, models.ForecastClosed},
		{models.DealStageLost, 90, models.ForecastClosed},
		{models.DealStageNegotiation, 70, models.ForecastCommit},
		{models.DealStageProposal, 69, models.ForecastBestCase},
		{models.DealStageProposal, 40, models.ForecastBestCase},
		{models.DealStageLead, 39, models.ForecastPipeline},
		{models.DealStageLead, 0, models.ForecastPipeline},
	} {
		if got := deriveForecastCategory(c.stage, c.prob); got != c.want {
			t.Errorf("derive(%s,%d) = %s, want %s", c.stage, c.prob, got, c.want)
		}
	}
}

func TestNormalizeDealLineItems(t *testing.T) {
	n := 0
	newID := func() string { n++; return "gen" }
	twelve := 12
	items, sum, err := NormalizeDealLineItems([]DealLineItemInput{
		{Product: "Arabica", Quantity: 3, UnitPrice: 33.333, DiscountPct: 10},              // 89.9991 -> 90.00
		{ID: "keep", Product: "Support", Quantity: 1, UnitPrice: 100, TermMonths: &twelve}, // 100
	}, newID)
	if err != nil {
		t.Fatal(err)
	}
	if items[0].Total != 90 || items[1].Total != 100 || sum != 190 {
		t.Fatalf("totals %v %v sum %v", items[0].Total, items[1].Total, sum)
	}
	if items[0].ID != "gen" || items[1].ID != "keep" || n != 1 {
		t.Fatalf("ids %q %q (gen calls %d)", items[0].ID, items[1].ID, n)
	}
	if items[1].TermMonths == nil || *items[1].TermMonths != 12 || items[0].TermMonths != nil {
		t.Fatal("term_months not carried")
	}
	for _, bad := range []DealLineItemInput{
		{Quantity: -1}, {UnitPrice: -1}, {DiscountPct: 101}, {DiscountPct: -0.5},
		{TermMonths: func() *int { v := -1; return &v }()},
	} {
		if _, _, err := NormalizeDealLineItems([]DealLineItemInput{bad}, newID); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%+v: err = %v, want ErrInvalidInput", bad, err)
		}
	}
	items, sum, err = NormalizeDealLineItems(nil, newID)
	if err != nil || len(items) != 0 || sum != 0 {
		t.Fatalf("empty: %v %v %v", items, sum, err)
	}
}

func TestParseQuarter(t *testing.T) {
	s, e, err := ParseQuarter("2026-Q4")
	if err != nil || !s.Equal(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)) || !e.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("2026-Q4 = %v %v %v", s, e, err)
	}
	for _, bad := range []string{"", "2026-Q5", "2026-11", "2026Q1", "26-Q1"} {
		if _, _, err := ParseQuarter(bad); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestParseNotificationPreferences(t *testing.T) {
	p, err := ParseNotificationPreferences([]byte(`{"events":{"deal_won":{"email":true},"mention":{"in_app":false,"email":true}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Events["deal_won"]; !got.InApp || !got.Email {
		t.Errorf("deal_won = %+v (in_app should keep its default)", got)
	}
	if got := p.Events["mention"]; got.InApp || !got.Email {
		t.Errorf("mention = %+v", got)
	}
	if got := p.Events["deal_lost"]; got != DefaultNotificationChannels {
		t.Errorf("omitted event = %+v, want default", got)
	}
	if len(p.Events) != len(NotificationEvents) {
		t.Errorf("events = %d, want %d", len(p.Events), len(NotificationEvents))
	}
	for _, bad := range []string{
		`{"events":{"deal_won":{"sms":true}}}`,
		`{"events":{"deal_exploded":{"email":true}}}`,
		`{"events":{"deal_won":{"email":"yes"}}}`,
		`{"events":{},"extra":1}`,
		`{"events":[]}`,
		`{}`,
		`[]`,
		`nope`,
	} {
		if _, err := ParseNotificationPreferences([]byte(bad)); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s: err = %v, want ErrInvalidInput", bad, err)
		}
	}
}

// slipReplay on hand-built timelines: no database.
func TestSlipReplay(t *testing.T) {
	d := func(y int, m time.Month, day int) time.Time { return time.Date(y, m, day, 12, 0, 0, 0, time.UTC) }
	ps, pe := "2025-01-01", "2025-04-01"
	t0 := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	cutoff := time.Date(2025, 4, 1, 0, 0, 0, 0, time.UTC)
	acc := map[string]*SlippageRow{}
	row := func(c string) *SlippageRow {
		if acc[c] == nil {
			acc[c] = &SlippageRow{Currency: c}
		}
		return acc[c]
	}
	run := func(sd *slipDeal) { slipReplay(sd, t0, cutoff, ps, pe, row) }

	// Starting, then slipped to next quarter.
	run(&slipDeal{createdAt: d(2024, 12, 1), current: slipState{"proposal", 100, "USD", "2025-05-01"},
		changes: map[string][]slipChange{"close_date": {{at: d(2025, 2, 10), from: "2025-03-01", to: "2025-05-01"}}}})
	// Pulled in from next quarter, still open: pulled_in + ending.
	run(&slipDeal{createdAt: d(2024, 12, 1), current: slipState{"proposal", 50, "USD", "2025-03-15"},
		changes: map[string][]slipChange{"close_date": {{at: d(2025, 1, 20), from: "2025-06-01", to: "2025-03-15"}}}})
	// Created in the quarter already closing in it, then won.
	run(&slipDeal{createdAt: d(2025, 1, 10), current: slipState{"won", 70, "USD", "2025-03-20"},
		changes: map[string][]slipChange{
			"stage":      {{at: d(2025, 1, 10), from: nil, to: "lead"}, {at: d(2025, 3, 1), from: "lead", to: "won"}},
			"close_date": {{at: d(2025, 1, 10), from: nil, to: "2025-03-20"}},
			"amount":     {{at: d(2025, 1, 10), from: nil, to: 70.0}},
		}})
	// No history, now won (synthesised open until won_at): starting + won.
	run(&slipDeal{createdAt: d(2024, 10, 1), current: slipState{"won", 30, "USD", "2025-03-30"},
		changes: map[string][]slipChange{"_stage_synth": {{at: d(2025, 3, 5), from: "open", to: "won"}}}})
	// Lost after the quarter's end: still in the ending of a past quarter.
	run(&slipDeal{createdAt: d(2024, 12, 1), current: slipState{"lost", 20, "UGX", "2025-02-01"},
		changes: map[string][]slipChange{"stage": {{at: d(2025, 5, 1), from: "proposal", to: "lost"}}}})

	usd, ugx := acc["USD"], acc["UGX"]
	if usd == nil || ugx == nil {
		t.Fatalf("rows: %+v", acc)
	}
	if usd.Starting != 130 || usd.StartingCount != 2 {
		t.Errorf("starting %v/%d", usd.Starting, usd.StartingCount)
	}
	if usd.SlippedOut != 100 || usd.SlippedOutCount != 1 {
		t.Errorf("slipped %v/%d", usd.SlippedOut, usd.SlippedOutCount)
	}
	if usd.PulledIn != 50 || usd.PulledInCount != 1 {
		t.Errorf("pulled %v/%d", usd.PulledIn, usd.PulledInCount)
	}
	if usd.Added != 70 || usd.AddedCount != 1 {
		t.Errorf("added %v/%d", usd.Added, usd.AddedCount)
	}
	if usd.Won != 100 || usd.WonCount != 2 {
		t.Errorf("won %v/%d", usd.Won, usd.WonCount)
	}
	if usd.Ending != 50 || usd.EndingCount != 1 {
		t.Errorf("ending %v/%d", usd.Ending, usd.EndingCount)
	}
	if ugx.StartingCount != 1 || ugx.EndingCount != 1 || ugx.LostCount != 0 {
		t.Errorf("ugx %+v", ugx)
	}
	for _, r := range acc {
		if r.StartingCount+r.AddedCount+r.PulledInCount-r.SlippedOutCount-r.WonCount-r.LostCount != r.EndingCount {
			t.Errorf("%s does not reconcile: %+v", r.Currency, r)
		}
	}
}
