package store

import (
	"context"
	"errors"
	"testing"

	"github.com/iag/crm/backend/internal/models"
)

func tierTarget(t *testing.T, repo *Repository, owner string, target float64) {
	t.Helper()
	if _, err := repo.CreateSalesTarget(context.Background(), SalesTargetInput{
		Name: "quota " + owner, Owner: owner, TargetUSD: target, // period defaults to the current quarter
	}); err != nil {
		t.Fatal(err)
	}
}

func tierWin(t *testing.T, repo *Repository, owner, currency string, amount float64) Commission {
	t.Helper()
	d := mustDeal(t, repo, owner, currency, amount)
	if _, err := repo.SetDealStage(context.Background(), d.ID, models.DealStageWon); err != nil {
		t.Fatal(err)
	}
	for _, c := range liveCommissions(t, repo, owner) {
		if c.DealID != nil && *c.DealID == d.ID && c.Status == CommissionAccrued {
			return c
		}
	}
	t.Fatalf("no accrual for deal %s", d.ID)
	return Commission{}
}

func fptr(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func TestIntegration_CommissionTiers(t *testing.T) {
	pool := testPool(t)
	repo := New(pool)
	commissionReset(t, pool)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DELETE FROM crm_sales_targets WHERE owner LIKE '%@comm.test'`); err != nil {
		t.Fatal(err)
	}

	plan := mustPlan(t, repo, map[string]any{
		"name": "Tiered", "rate_pct": 1.0, "effective_from": "2020-01-01",
		"tiers": []any{
			map[string]any{"threshold_pct": 100.0, "rate_pct": 8.0},
			map[string]any{"threshold_pct": 50.0, "rate_pct": 5.0},
		},
	})
	if len(plan.Tiers) != 2 || plan.Tiers[0].ThresholdPct != 50 {
		t.Fatalf("plan tiers = %v, want sorted", plan.Tiers)
	}

	// Attainment climbs as the rep wins: 30% (below every tier: flat), 70%
	// (50% tier), 110% (100% tier). Each deal sees only wins up to its own.
	rep := "tiers@comm.test"
	tierTarget(t, repo, rep, 1000)
	for _, c := range []struct {
		amount     float64
		rate       float64
		tier, att  any
		commission float64
	}{
		{300, 1, nil, 30.0, 3},
		{400, 5, 50.0, 70.0, 20},
		{400, 8, 100.0, 110.0, 32},
	} {
		got := tierWin(t, repo, rep, "USD", c.amount)
		if got.RatePct != c.rate || fptr(got.TierThresholdPct) != c.tier || fptr(got.AttainmentPct) != c.att || got.Amount != c.commission {
			t.Errorf("win %v: rate %v tier %v att %v amount %v; want %v %v %v %v", c.amount,
				got.RatePct, fptr(got.TierThresholdPct), fptr(got.AttainmentPct), got.Amount,
				c.rate, c.tier, c.att, c.commission)
		}
	}

	// A deal in another currency has no comparable (USD) target: flat rate.
	got := tierWin(t, repo, rep, "UGX", 1_000_000)
	if got.RatePct != 1 || got.TierThresholdPct != nil || got.AttainmentPct != nil {
		t.Errorf("UGX: rate %v tier %v att %v, want flat 1 with no attainment", got.RatePct, fptr(got.TierThresholdPct), fptr(got.AttainmentPct))
	}

	// No sales target for the owner: flat rate, attainment not computed.
	got = tierWin(t, repo, "notarget@comm.test", "USD", 5000)
	if got.RatePct != 1 || got.TierThresholdPct != nil || got.AttainmentPct != nil {
		t.Errorf("no target: rate %v tier %v att %v", got.RatePct, fptr(got.TierThresholdPct), fptr(got.AttainmentPct))
	}

	// A plan with no tiers ignores attainment entirely.
	flatOwner := "flat@comm.test"
	mustPlan(t, repo, map[string]any{"name": "Flat", "rate_pct": 3.0, "owner_id": flatOwner, "effective_from": "2020-01-01"})
	tierTarget(t, repo, flatOwner, 100)
	got = tierWin(t, repo, flatOwner, "USD", 500)
	if got.RatePct != 3 || got.TierThresholdPct != nil || got.AttainmentPct != nil {
		t.Errorf("flat plan: rate %v tier %v att %v", got.RatePct, fptr(got.TierThresholdPct), fptr(got.AttainmentPct))
	}

	// An edit to a still-accrued accrual re-reads the plan: clearing the tiers
	// drops the tier fields on the next sync.
	if _, err := repo.PatchCommissionPlan(ctx, plan.ID, map[string]any{"tiers": nil}); err != nil {
		t.Fatal(err)
	}
	c := liveCommissions(t, repo, rep)
	var dealID string
	for _, x := range c {
		if x.RatePct == 8 {
			dealID = *x.DealID
		}
	}
	if _, err := repo.PatchDeal(ctx, dealID, map[string]any{"description": "touch"}); err != nil {
		t.Fatal(err)
	}
	for _, x := range liveCommissions(t, repo, rep) {
		if *x.DealID == dealID && (x.RatePct != 1 || x.TierThresholdPct != nil || x.AttainmentPct != nil || x.Amount != 4) {
			t.Errorf("after clearing tiers: %+v", x)
		}
	}

	// Validation surfaces through the plan API.
	if _, err := repo.CreateCommissionPlan(ctx, map[string]any{
		"name": "Bad", "rate_pct": 1.0,
		"tiers": []any{map[string]any{"threshold_pct": 10.0, "rate_pct": 1.0}, map[string]any{"threshold_pct": 10.0, "rate_pct": 2.0}},
	}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("duplicate thresholds: %v", err)
	}
	p, err := repo.GetCommissionPlan(ctx, plan.ID)
	if err != nil || p.Tiers == nil || len(p.Tiers) != 0 {
		t.Errorf("cleared tiers read back as %v (%v), want []", p.Tiers, err)
	}
}
