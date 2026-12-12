package store

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/iag/crm/backend/internal/models"
)

// Tiered commission rates (db/migrations/0024_commission_tiers.sql).
//
// When a deal is won under a plan with tiers, the owner's attainment for the
// calendar quarter of won_at picks the rate:
//
//	attainment_pct = won amount / sales target × 100
//
//   - won amount: the owner's won deals in the quarter up to and including this
//     deal's won time, in the deal's currency. "Won" and "in the quarter"
//     follow GET /v1/sales-targets/progress (store.wonDealAmount): stage won,
//     COALESCE(won_at, updated_at) inside the quarter, owner compared
//     case-insensitively. Deals won later in the quarter do not change an
//     earlier deal's rate.
//   - sales target: the owner's active crm_sales_targets rows for the quarter
//     ("YYYY-Qn") with target_usd > 0, summed — the same rows the progress
//     endpoint reads (no budget-plan fallback: that is an org figure, not a
//     rep's quota).
//   - Targets are kept in USD only (crm_sales_targets.target_usd). A deal in
//     another currency has no comparable target, so it gets the flat rate;
//     amounts are never converted.
//
// The rate is the rate_pct of the highest tier whose threshold_pct ≤
// attainment_pct. The plan's flat rate_pct applies when the plan has no tiers,
// the owner has no comparable target, or attainment is below every threshold.

// CommissionTier is one step of a tiered plan.
type CommissionTier struct {
	ThresholdPct float64 `json:"threshold_pct"`
	RatePct      float64 `json:"rate_pct"`
}

// commissionRate is the rate an accrual uses and why.
type commissionRate struct {
	RatePct          float64
	TierThresholdPct *float64 // nil = flat rate
	AttainmentPct    *float64 // nil = not computed
}

// TargetCurrency is the currency crm_sales_targets amounts are kept in.
const TargetCurrency = "USD"

func decodeTiers(b []byte) []CommissionTier {
	out := []CommissionTier{}
	if len(b) > 0 {
		_ = json.Unmarshal(b, &out)
	}
	if out == nil {
		out = []CommissionTier{}
	}
	return out
}

func encodeTiers(t []CommissionTier) []byte {
	if t == nil {
		t = []CommissionTier{}
	}
	b, _ := json.Marshal(t)
	return b
}

// parseTiers validates a plan body's tiers: null or [] clears; otherwise an
// array of {threshold_pct 0–1000, rate_pct 0–100} with unique thresholds,
// returned sorted ascending by threshold. Errors wrap ErrInvalidInput.
func parseTiers(v any) ([]CommissionTier, error) {
	bad := func(msg string, a ...any) error {
		return fmt.Errorf("%w: "+msg, append([]any{ErrInvalidInput}, a...)...)
	}
	if v == nil {
		return []CommissionTier{}, nil
	}
	arr, ok := v.([]any)
	if !ok {
		return nil, bad("tiers must be an array of {threshold_pct, rate_pct}")
	}
	out := make([]CommissionTier, 0, len(arr))
	seen := map[float64]bool{}
	for i, el := range arr {
		m, ok := el.(map[string]any)
		if !ok {
			return nil, bad("tiers[%d] must be an object {threshold_pct, rate_pct}", i)
		}
		for k := range m {
			if k != "threshold_pct" && k != "rate_pct" {
				return nil, bad("tiers[%d]: unknown key %q", i, k)
			}
		}
		th, ok := jsonNumber(m["threshold_pct"])
		if !ok || th < 0 || th > 1000 {
			return nil, bad("tiers[%d].threshold_pct must be a number between 0 and 1000", i)
		}
		rate, ok := jsonNumber(m["rate_pct"])
		if !ok || rate < 0 || rate > 100 {
			return nil, bad("tiers[%d].rate_pct must be a number between 0 and 100", i)
		}
		if seen[th] {
			return nil, bad("tiers: threshold_pct %v appears twice", th)
		}
		seen[th] = true
		out = append(out, CommissionTier{ThresholdPct: th, RatePct: rate})
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ThresholdPct < out[b].ThresholdPct })
	return out, nil
}

// pickTier returns the highest tier whose threshold ≤ attainment.
func pickTier(tiers []CommissionTier, attainment float64) (CommissionTier, bool) {
	var best CommissionTier
	found := false
	for _, t := range tiers {
		if t.ThresholdPct <= attainment && (!found || t.ThresholdPct > best.ThresholdPct) {
			best, found = t, true
		}
	}
	return best, found
}

// planRate decides the rate for a deal won by owner in currency at wonAt.
func (r *Repository) planRate(ctx context.Context, plan CommissionPlan, owner, currency string, wonAt time.Time) (commissionRate, error) {
	flat := commissionRate{RatePct: plan.RatePct}
	if len(plan.Tiers) == 0 || !strings.EqualFold(currency, TargetCurrency) || strings.TrimSpace(owner) == "" {
		return flat, nil
	}
	period := currentSalesPeriod(wonAt.UTC())
	target, err := r.ownerQuarterTarget(ctx, owner, period)
	if err != nil || target <= 0 {
		return flat, err
	}
	start, _ := periodBounds(period, wonAt)
	made, err := r.wonDealAmountThrough(ctx, start, wonAt, owner, currency)
	if err != nil {
		return flat, err
	}
	att := math.Round(made/target*100*10000) / 10000
	out := commissionRate{RatePct: plan.RatePct, AttainmentPct: &att}
	if t, ok := pickTier(plan.Tiers, att); ok {
		th := t.ThresholdPct
		out.RatePct = t.RatePct
		out.TierThresholdPct = &th
	}
	return out, nil
}

// ownerQuarterTarget sums the owner's active quotas for period, using the
// same rows SalesTargetProgress counts (active, target_usd > 0).
func (r *Repository) ownerQuarterTarget(ctx context.Context, owner, period string) (float64, error) {
	targets, err := r.ListSalesTargets(ctx, period)
	if err != nil {
		return 0, err
	}
	var sum float64
	for _, t := range targets {
		if strings.EqualFold(t.Status, "active") && t.TargetUSD > 0 &&
			strings.EqualFold(strings.TrimSpace(t.Owner), strings.TrimSpace(owner)) {
			sum += t.TargetUSD
		}
	}
	return sum, nil
}

// wonDealAmountThrough is wonDealAmount narrowed to one currency and to deals
// won at or before through (inclusive), from start.
func (r *Repository) wonDealAmountThrough(ctx context.Context, start, through time.Time, owner, currency string) (float64, error) {
	var total float64
	err := r.db(ctx).QueryRow(ctx, `
		SELECT COALESCE(SUM(amount), 0)::float8
		FROM crm_deals
		WHERE stage = $5
		  AND COALESCE(won_at, updated_at) >= $1
		  AND COALESCE(won_at, updated_at) <= $2
		  AND lower(owner) = lower($3)
		  AND upper(currency) = upper($4)`,
		start, through, strings.TrimSpace(owner), currency, models.DealStageWon).Scan(&total)
	return total, err
}
