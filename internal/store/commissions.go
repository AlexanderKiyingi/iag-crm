package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/iag/crm/backend/internal/models"
)

// Commission statuses. accrued -> approved -> paid; accrued|approved ->
// reversed when the deal stops being won. See db/migrations/0022_commissions.sql.
const (
	CommissionAccrued  = "accrued"
	CommissionApproved = "approved"
	CommissionPaid     = "paid"
	CommissionReversed = "reversed"
)

// CommissionStatuses is the status vocabulary, in lifecycle order.
var CommissionStatuses = []string{CommissionAccrued, CommissionApproved, CommissionPaid, CommissionReversed}

// ErrNotApproved is returned by PayCommissions when any id is not approved.
// It wraps ErrConflict so handlers can answer 409 without a second check.
var ErrNotApproved = fmt.Errorf("%w: commission not approved", ErrConflict)

// CommissionPlan is a flat percentage of the won deal amount.
//
// OwnerID nil = applies to every owner; Currency nil = any currency.
// EffectiveFrom / EffectiveTo are calendar dates (YYYY-MM-DD), inclusive.
type CommissionPlan struct {
	ID            string  `json:"id"`
	Name          string  `json:"name"`
	RatePct       float64 `json:"rate_pct"`
	OwnerID       *string `json:"owner_id"`
	Currency      *string `json:"currency"`
	EffectiveFrom string  `json:"effective_from"`
	EffectiveTo   *string `json:"effective_to"`
	Active        bool    `json:"active"`
	// Tiers, ascending by threshold; empty = flat RatePct. See
	// commission_tiers.go.
	Tiers     []CommissionTier `json:"tiers"`
	CreatedAt time.Time        `json:"created_at"`
	UpdatedAt time.Time        `json:"updated_at"`
}

// Commission is one accrual against a won deal. Money is in Currency (the
// deal's) and is never converted.
type Commission struct {
	ID          string  `json:"id"`
	DealID      *string `json:"deal_id"`
	DealName    string  `json:"deal_name"`
	DealCode    string  `json:"deal_code,omitempty"`
	AccountName string  `json:"account_name"`
	OwnerID     string  `json:"owner_id"`
	OwnerName   string  `json:"owner_name"`
	PlanID      *string `json:"plan_id"`
	PlanName    string  `json:"plan_name"`
	DealAmount  float64 `json:"deal_amount"`
	Currency    string  `json:"currency"`
	RatePct     float64 `json:"rate_pct"`
	Amount      float64 `json:"amount"`
	// TierThresholdPct is the tier whose rate applied (nil = the plan's flat
	// rate); AttainmentPct is the owner's quarter attainment it was chosen by
	// (nil = not computed: no tiers, or no comparable sales target).
	TierThresholdPct *float64   `json:"tier_threshold_pct"`
	AttainmentPct    *float64   `json:"attainment_pct"`
	Status           string     `json:"status"`
	WonAt            time.Time  `json:"won_at"`
	ApprovedAt       *time.Time `json:"approved_at"`
	ApprovedBy       *string    `json:"approved_by"`
	PaidAt           *time.Time `json:"paid_at"`
	PayoutRef        *string    `json:"payout_ref"`
	ReversedAt       *time.Time `json:"reversed_at"`
	Reason           *string    `json:"reason"`
}

// CommissionSummaryRow is one owner in one currency for a period. Amounts are
// never added across currencies.
type CommissionSummaryRow struct {
	OwnerID   string  `json:"owner_id"`
	OwnerName string  `json:"owner_name"`
	Currency  string  `json:"currency"`
	DealsWon  int     `json:"deals_won"`
	Accrued   float64 `json:"accrued"`
	Approved  float64 `json:"approved"`
	Paid      float64 `json:"paid"`
}

// CommissionFilter narrows GET /commissions and the summary.
type CommissionFilter struct {
	// Period is YYYY-MM on won_at (UTC); "" = all time.
	Period string
	// OwnerID is the caller's ?owner_id= filter. It narrows only.
	OwnerID string
	// ScopeOwner is the enforced visibility boundary (a rep's own email),
	// never taken from request input. "" = unrestricted.
	ScopeOwner string
	Status     string
	Limit      int
	Offset     int
}

// CommissionSyncResult reports a backfill run.
type CommissionSyncResult struct {
	Scanned int `json:"scanned"`
	Created int `json:"created"`
	NoPlan  int `json:"no_plan"`
}

// ParseCommissionPeriod validates YYYY-MM and returns the [start, end) month in
// UTC. "" returns zero times and ok.
func ParseCommissionPeriod(period string) (time.Time, time.Time, error) {
	period = strings.TrimSpace(period)
	if period == "" {
		return time.Time{}, time.Time{}, nil
	}
	start, err := time.Parse("2006-01", period)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("%w: period must be YYYY-MM", ErrInvalidInput)
	}
	return start, start.AddDate(0, 1, 0), nil
}

// ---------------------------------------------------------------------------
// Plans
// ---------------------------------------------------------------------------

const planCols = `id::text, name, rate_pct::float8, owner_id, currency, effective_from::text,
	effective_to::text, active, created_at, updated_at, tiers`

func scanPlan(row pgx.Row) (CommissionPlan, error) {
	var p CommissionPlan
	var tiers []byte
	err := row.Scan(&p.ID, &p.Name, &p.RatePct, &p.OwnerID, &p.Currency, &p.EffectiveFrom,
		&p.EffectiveTo, &p.Active, &p.CreatedAt, &p.UpdatedAt, &tiers)
	p.Tiers = decodeTiers(tiers)
	return p, err
}

func (r *Repository) ListCommissionPlans(ctx context.Context) ([]CommissionPlan, error) {
	rows, err := r.db(ctx).Query(ctx, `SELECT `+planCols+` FROM crm_commission_plans
		ORDER BY active DESC, effective_from DESC, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CommissionPlan{}
	for rows.Next() {
		p, err := scanPlan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (r *Repository) GetCommissionPlan(ctx context.Context, id string) (CommissionPlan, error) {
	if !isUUID(id) {
		return CommissionPlan{}, pgx.ErrNoRows
	}
	return scanPlan(r.db(ctx).QueryRow(ctx, `SELECT `+planCols+` FROM crm_commission_plans WHERE id = $1`, id))
}

// planFields applies a JSON body to p. create=true requires name and rate_pct
// and defaults effective_from to today (UTC). Keys absent from body are left
// alone; owner_id / currency / effective_to accept null or "" to clear.
func planFields(p *CommissionPlan, body map[string]any, create bool) error {
	bad := func(msg string) error { return fmt.Errorf("%w: %s", ErrInvalidInput, msg) }

	if v, ok := body["name"]; ok {
		s, _ := v.(string)
		if strings.TrimSpace(s) == "" {
			return bad("name is required")
		}
		p.Name = strings.TrimSpace(s)
	} else if create {
		return bad("name is required")
	}

	if v, ok := body["rate_pct"]; ok {
		f, ok := jsonNumber(v)
		if !ok || f < 0 || f > 100 {
			return bad("rate_pct must be a number between 0 and 100")
		}
		p.RatePct = f
	} else if create {
		return bad("rate_pct is required")
	}

	if v, ok := body["owner_id"]; ok {
		s, isStr := v.(string)
		if v != nil && !isStr {
			return bad("owner_id must be a string or null")
		}
		p.OwnerID = nilIfBlank(s)
	}

	if v, ok := body["currency"]; ok {
		s, isStr := v.(string)
		if v != nil && !isStr {
			return bad("currency must be a string or null")
		}
		s = strings.ToUpper(strings.TrimSpace(s))
		if s != "" && !models.ValidCurrency(s) {
			return bad("currency must be a three-letter ISO code or null")
		}
		p.Currency = nilIfBlank(s)
	}

	if v, ok := body["effective_from"]; ok {
		d, ok := jsonDate(v)
		if !ok || d == nil {
			return bad("effective_from must be a date (YYYY-MM-DD)")
		}
		p.EffectiveFrom = *d
	} else if create {
		p.EffectiveFrom = time.Now().UTC().Format("2006-01-02")
	}

	if v, ok := body["effective_to"]; ok {
		d, ok := jsonDate(v)
		if !ok {
			return bad("effective_to must be a date (YYYY-MM-DD) or null")
		}
		p.EffectiveTo = d
	}
	if p.EffectiveTo != nil && *p.EffectiveTo < p.EffectiveFrom {
		return bad("effective_to must not be before effective_from")
	}

	if v, ok := body["tiers"]; ok {
		tiers, err := parseTiers(v)
		if err != nil {
			return err
		}
		p.Tiers = tiers
	}

	if v, ok := body["active"]; ok {
		b, isBool := v.(bool)
		if !isBool {
			return bad("active must be a boolean")
		}
		p.Active = b
	} else if create {
		p.Active = true
	}
	return nil
}

func (r *Repository) CreateCommissionPlan(ctx context.Context, body map[string]any) (CommissionPlan, error) {
	var p CommissionPlan
	if err := planFields(&p, body, true); err != nil {
		return p, err
	}
	id := r.NewID()
	_, err := r.db(ctx).Exec(ctx, `
		INSERT INTO crm_commission_plans
			(id, name, rate_pct, owner_id, currency, effective_from, effective_to, active, tiers)
		VALUES ($1, $2, $3, $4, $5, $6::date, $7::date, $8, $9)`,
		id, p.Name, p.RatePct, p.OwnerID, p.Currency, p.EffectiveFrom, p.EffectiveTo, p.Active, encodeTiers(p.Tiers))
	if err != nil {
		return p, err
	}
	return r.GetCommissionPlan(ctx, id)
}

func (r *Repository) PatchCommissionPlan(ctx context.Context, id string, body map[string]any) (CommissionPlan, error) {
	cur, err := r.GetCommissionPlan(ctx, id)
	if err != nil {
		return cur, err
	}
	if err := planFields(&cur, body, false); err != nil {
		return cur, err
	}
	_, err = r.db(ctx).Exec(ctx, `
		UPDATE crm_commission_plans
		SET name = $2, rate_pct = $3, owner_id = $4, currency = $5,
		    effective_from = $6::date, effective_to = $7::date, active = $8, tiers = $9, updated_at = NOW()
		WHERE id = $1`,
		id, cur.Name, cur.RatePct, cur.OwnerID, cur.Currency, cur.EffectiveFrom, cur.EffectiveTo, cur.Active,
		encodeTiers(cur.Tiers))
	if err != nil {
		return cur, err
	}
	return r.GetCommissionPlan(ctx, id)
}

// DeleteCommissionPlan removes a plan no accrual references. A referenced plan
// returns ErrConflict: deactivate it instead (PATCH active=false).
func (r *Repository) DeleteCommissionPlan(ctx context.Context, id string) error {
	if !isUUID(id) {
		return pgx.ErrNoRows
	}
	return r.WithinTx(ctx, func(ctx context.Context) error {
		// The row lock pairs with matchPlan's FOR SHARE: an accrual being
		// written against this plan either commits first (and is seen below)
		// or waits and then finds the plan gone.
		var one int
		if err := r.db(ctx).QueryRow(ctx,
			`SELECT 1 FROM crm_commission_plans WHERE id = $1 FOR UPDATE`, id).Scan(&one); err != nil {
			return err
		}
		var referenced bool
		if err := r.db(ctx).QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM crm_commissions WHERE plan_id = $1)`, id).Scan(&referenced); err != nil {
			return err
		}
		if referenced {
			return fmt.Errorf("%w: plan has accruals; deactivate it instead", ErrConflict)
		}
		_, err := r.db(ctx).Exec(ctx, `DELETE FROM crm_commission_plans WHERE id = $1`, id)
		return err
	})
}

// matchPlan returns the plan that governs a deal won by owner in currency on
// wonDate, or ok=false. An owner's own plan beats an everyone-plan; then a
// currency-specific plan beats an any-currency one; then the most recently
// effective, then the most recently created.
func (r *Repository) matchPlan(ctx context.Context, owner, currency string, wonDate time.Time) (CommissionPlan, bool, error) {
	if strings.TrimSpace(owner) == "" {
		return CommissionPlan{}, false, nil
	}
	p, err := scanPlan(r.db(ctx).QueryRow(ctx, `
		SELECT `+planCols+` FROM crm_commission_plans
		WHERE active
		  AND (owner_id IS NULL OR lower(owner_id) = lower($1))
		  AND (currency IS NULL OR currency = $2)
		  AND effective_from <= $3::date
		  AND (effective_to IS NULL OR effective_to >= $3::date)
		ORDER BY (owner_id IS NULL), (currency IS NULL), effective_from DESC, created_at DESC
		LIMIT 1
		FOR SHARE`, strings.TrimSpace(owner), currency, wonDate.UTC().Format("2006-01-02")))
	if errors.Is(err, pgx.ErrNoRows) {
		return CommissionPlan{}, false, nil
	}
	if err != nil {
		return CommissionPlan{}, false, err
	}
	return p, true, nil
}

// ---------------------------------------------------------------------------
// Accrual hook — called from every deal write path
// ---------------------------------------------------------------------------

// afterDealWrite brings the deal's commission accrual in line with its stage,
// then returns the deal. CreateDeal, PatchDeal and SetDealStage end with it so
// no path that moves a deal into or out of won can skip the accrual. It runs on
// the caller's transaction when there is one (r.db(ctx)).
func (r *Repository) afterDealWrite(ctx context.Context, dealID string) (models.Deal, error) {
	if _, err := r.SyncDealCommission(ctx, dealID); err != nil {
		return models.Deal{}, fmt.Errorf("commission accrual: %w", err)
	}
	return r.GetDeal(ctx, dealID)
}

type dealSnapshot struct {
	stage, owner, currency, name, account string
	amount                                float64
	wonAt                                 time.Time
}

// SyncDealCommission is state-driven and idempotent:
//
//   - deal won, no live accrual: pick a plan on the won date and insert one
//     (none if no plan matches). Returns created=true when a row was written.
//   - deal won, live accrual still 'accrued': refresh it from the deal (amount,
//     currency, owner, name may have been edited) and the plan that now
//     matches; reverse it if none does. Approved/paid rows are not touched.
//   - deal not won (reopened, lost): accrued/approved rows become reversed.
//     Paid rows are left as they are: clawback is a manual decision.
//
// The deal row is locked first so concurrent stage changes serialise.
func (r *Repository) SyncDealCommission(ctx context.Context, dealID string) (created bool, err error) {
	if !isUUID(dealID) {
		return false, nil
	}
	var d dealSnapshot
	err = r.db(ctx).QueryRow(ctx, `
		SELECT stage, owner, currency, name, account_name, amount::float8,
		       COALESCE(won_at, updated_at, created_at)
		FROM crm_deals WHERE id = $1 FOR UPDATE`, dealID).
		Scan(&d.stage, &d.owner, &d.currency, &d.name, &d.account, &d.amount, &d.wonAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	d.owner = strings.TrimSpace(d.owner)
	d.currency = strings.ToUpper(strings.TrimSpace(d.currency))
	if d.currency == "" {
		d.currency = models.DefaultCurrency
	}

	if d.stage != models.DealStageWon {
		reason := "deal reopened (stage " + d.stage + ")"
		if d.stage == models.DealStageLost {
			reason = "deal lost"
		}
		return false, r.reverseDealCommissions(ctx, dealID, reason)
	}

	var liveID, liveStatus string
	var liveWonAt time.Time
	err = r.db(ctx).QueryRow(ctx, `
		SELECT id::text, status, won_at FROM crm_commissions
		WHERE deal_id = $1 AND status <> 'reversed' FOR UPDATE`, dealID).
		Scan(&liveID, &liveStatus, &liveWonAt)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		plan, ok, err := r.matchPlan(ctx, d.owner, d.currency, d.wonAt)
		if err != nil || !ok {
			return false, err
		}
		rate, err := r.planRate(ctx, plan, d.owner, d.currency, d.wonAt)
		if err != nil {
			return false, err
		}
		tag, err := r.db(ctx).Exec(ctx, `
			INSERT INTO crm_commissions
				(id, deal_id, deal_name, account_name, owner_id, plan_id, plan_name,
				 deal_amount, currency, rate_pct, amount, status, won_at,
				 tier_threshold_pct, attainment_pct)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8::numeric, $9, $10::numeric,
			        ROUND($8::numeric * $10::numeric / 100, 2), 'accrued', $11, $12, $13)
			ON CONFLICT (deal_id) WHERE status <> 'reversed' DO NOTHING`,
			r.NewID(), dealID, d.name, d.account, d.owner, plan.ID, plan.Name,
			d.amount, d.currency, rate.RatePct, d.wonAt, rate.TierThresholdPct, rate.AttainmentPct)
		if err != nil {
			return false, err
		}
		return tag.RowsAffected() == 1, nil
	case err != nil:
		return false, err
	}

	if liveStatus != CommissionAccrued {
		return false, nil
	}
	// Still provisional: follow the deal. The won date stays the first one.
	plan, ok, err := r.matchPlan(ctx, d.owner, d.currency, liveWonAt)
	if err != nil {
		return false, err
	}
	if !ok {
		_, err = r.db(ctx).Exec(ctx, `
			UPDATE crm_commissions SET status = 'reversed', reversed_at = NOW(), updated_at = NOW(),
			       reason = 'no commission plan matches the deal after it was edited'
			WHERE id = $1`, liveID)
		return false, err
	}
	rate, err := r.planRate(ctx, plan, d.owner, d.currency, liveWonAt)
	if err != nil {
		return false, err
	}
	_, err = r.db(ctx).Exec(ctx, `
		UPDATE crm_commissions
		SET deal_name = $2, account_name = $3, owner_id = $4, plan_id = $5, plan_name = $6,
		    deal_amount = $7::numeric, currency = $8, rate_pct = $9::numeric,
		    amount = ROUND($7::numeric * $9::numeric / 100, 2),
		    tier_threshold_pct = $10::numeric, attainment_pct = $11::numeric, updated_at = NOW()
		WHERE id = $1
		  AND (deal_name, account_name, owner_id, plan_id, plan_name, deal_amount, currency, rate_pct,
		       tier_threshold_pct, attainment_pct)
		      IS DISTINCT FROM ($2, $3, $4, $5::uuid, $6, $7::numeric, $8, $9::numeric,
		       $10::numeric, $11::numeric)`,
		liveID, d.name, d.account, d.owner, plan.ID, plan.Name, d.amount, d.currency, rate.RatePct,
		rate.TierThresholdPct, rate.AttainmentPct)
	return false, err
}

// reverseDealCommissions reverses the deal's unpaid accruals with reason.
func (r *Repository) reverseDealCommissions(ctx context.Context, dealID, reason string) error {
	if !isUUID(dealID) {
		return nil // not a deal id; the caller's own query reports it
	}
	if _, err := r.db(ctx).Exec(ctx, `
		UPDATE crm_commissions
		SET status = 'reversed', reversed_at = NOW(), reason = $2, updated_at = NOW()
		WHERE deal_id = $1 AND status IN ('accrued', 'approved')`, dealID, reason); err != nil {
		return err
	}
	var paid int
	if err := r.db(ctx).QueryRow(ctx, `
		SELECT COUNT(*)::int FROM crm_commissions WHERE deal_id = $1 AND status = 'paid'`, dealID).
		Scan(&paid); err != nil {
		return err
	}
	if paid > 0 {
		slog.Warn("deal left won with a paid commission; paid accrual kept, clawback is manual",
			"deal", dealID, "reason", reason, "paid_accruals", paid)
	}
	return nil
}

// SyncCommissions backfills accruals for won deals that have no live accrual.
// Each deal runs in its own transaction so one bad row cannot block the rest.
func (r *Repository) SyncCommissions(ctx context.Context) (CommissionSyncResult, error) {
	var res CommissionSyncResult
	rows, err := r.db(ctx).Query(ctx, `
		SELECT d.id::text FROM crm_deals d
		WHERE d.stage = 'won'
		  AND NOT EXISTS (SELECT 1 FROM crm_commissions c
		                  WHERE c.deal_id = d.id AND c.status <> 'reversed')
		ORDER BY COALESCE(d.won_at, d.updated_at)`)
	if err != nil {
		return res, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return res, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, err
	}
	for _, id := range ids {
		res.Scanned++
		var created bool
		if err := r.WithinTx(ctx, func(ctx context.Context) error {
			var e error
			created, e = r.SyncDealCommission(ctx, id)
			return e
		}); err != nil {
			return res, fmt.Errorf("deal %s: %w", id, err)
		}
		if created {
			res.Created++
		} else {
			res.NoPlan++
		}
	}
	return res, nil
}

// ---------------------------------------------------------------------------
// Accrual reads and transitions
// ---------------------------------------------------------------------------

const commissionCols = `id::text, deal_id::text, deal_name, account_name, owner_id, plan_id::text,
	plan_name, deal_amount::float8, currency, rate_pct::float8, amount::float8, status, won_at,
	approved_at, approved_by, paid_at, payout_ref, reversed_at, reason,
	tier_threshold_pct::float8, attainment_pct::float8,
	COALESCE((SELECT d.code FROM crm_deals d WHERE d.id = crm_commissions.deal_id), '')`

func scanCommission(row pgx.Row) (Commission, error) {
	var c Commission
	err := row.Scan(&c.ID, &c.DealID, &c.DealName, &c.AccountName, &c.OwnerID, &c.PlanID,
		&c.PlanName, &c.DealAmount, &c.Currency, &c.RatePct, &c.Amount, &c.Status, &c.WonAt,
		&c.ApprovedAt, &c.ApprovedBy, &c.PaidAt, &c.PayoutRef, &c.ReversedAt, &c.Reason,
		&c.TierThresholdPct, &c.AttainmentPct, &c.DealCode)
	// The CRM keeps no user directory: the owner is identified by the email on
	// the deal, so that is also the display name.
	c.OwnerName = c.OwnerID
	return c, err
}

func commissionWhere(f CommissionFilter) (string, []any, error) {
	where := []string{"1=1"}
	args := []any{}
	add := func(cond string, v any) {
		args = append(args, v)
		where = append(where, fmt.Sprintf(cond, len(args)))
	}
	start, end, err := ParseCommissionPeriod(f.Period)
	if err != nil {
		return "", nil, err
	}
	if !start.IsZero() {
		add("won_at >= $%d", start)
		add("won_at < $%d", end)
	}
	if s := strings.TrimSpace(f.ScopeOwner); s != "" {
		add("lower(owner_id) = lower($%d)", s)
	}
	if s := strings.TrimSpace(f.OwnerID); s != "" {
		add("lower(owner_id) = lower($%d)", s)
	}
	if s := strings.TrimSpace(f.Status); s != "" {
		if !models.InVocab(s, CommissionStatuses) {
			return "", nil, fmt.Errorf("%w: %s", ErrInvalidInput, models.VocabError("status", CommissionStatuses))
		}
		add("status = $%d", s)
	}
	return strings.Join(where, " AND "), args, nil
}

func (r *Repository) ListCommissions(ctx context.Context, f CommissionFilter) ([]Commission, int, error) {
	whereSQL, args, err := commissionWhere(f)
	if err != nil {
		return nil, 0, err
	}
	var total int
	if err := r.db(ctx).QueryRow(ctx, `SELECT COUNT(*)::int FROM crm_commissions WHERE `+whereSQL, args...).
		Scan(&total); err != nil {
		return nil, 0, err
	}
	n := len(args)
	args = append(args, ClampLimit(f.Limit), max(f.Offset, 0))
	rows, err := r.db(ctx).Query(ctx, `SELECT `+commissionCols+` FROM crm_commissions WHERE `+whereSQL+
		` ORDER BY won_at DESC, created_at DESC LIMIT $`+strconv.Itoa(n+1)+` OFFSET $`+strconv.Itoa(n+2), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []Commission{}
	for rows.Next() {
		c, err := scanCommission(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, c)
	}
	return out, total, rows.Err()
}

func (r *Repository) GetCommission(ctx context.Context, id string) (Commission, error) {
	if !isUUID(id) {
		return Commission{}, pgx.ErrNoRows
	}
	return scanCommission(r.db(ctx).QueryRow(ctx, `SELECT `+commissionCols+` FROM crm_commissions WHERE id = $1`, id))
}

// CommissionSummary returns one row per owner per currency. Reversed accruals
// are excluded; deals_won counts the deals with a live accrual in the period.
func (r *Repository) CommissionSummary(ctx context.Context, f CommissionFilter) ([]CommissionSummaryRow, error) {
	f.Status = ""
	whereSQL, args, err := commissionWhere(f)
	if err != nil {
		return nil, err
	}
	rows, err := r.db(ctx).Query(ctx, `
		SELECT owner_id, currency,
		       COUNT(DISTINCT deal_id)::int,
		       COALESCE(SUM(amount) FILTER (WHERE status = 'accrued'), 0)::float8,
		       COALESCE(SUM(amount) FILTER (WHERE status = 'approved'), 0)::float8,
		       COALESCE(SUM(amount) FILTER (WHERE status = 'paid'), 0)::float8
		FROM crm_commissions
		WHERE status <> 'reversed' AND `+whereSQL+`
		GROUP BY owner_id, currency
		ORDER BY owner_id, currency`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CommissionSummaryRow{}
	for rows.Next() {
		var s CommissionSummaryRow
		if err := rows.Scan(&s.OwnerID, &s.Currency, &s.DealsWon, &s.Accrued, &s.Approved, &s.Paid); err != nil {
			return nil, err
		}
		s.OwnerName = s.OwnerID
		out = append(out, s)
	}
	return out, rows.Err()
}

// ApproveCommission moves one accrual accrued -> approved. pgx.ErrNoRows when
// it does not exist; ErrConflict when it is in any other status.
func (r *Repository) ApproveCommission(ctx context.Context, id, approvedBy string) (Commission, error) {
	if !isUUID(id) {
		return Commission{}, pgx.ErrNoRows
	}
	var out Commission
	err := r.WithinTx(ctx, func(ctx context.Context) error {
		cur, err := scanCommission(r.db(ctx).QueryRow(ctx,
			`SELECT `+commissionCols+` FROM crm_commissions WHERE id = $1 FOR UPDATE`, id))
		if err != nil {
			return err
		}
		if cur.Status != CommissionAccrued {
			return fmt.Errorf("%w: commission is %s, only accrued can be approved", ErrConflict, cur.Status)
		}
		if _, err := r.db(ctx).Exec(ctx, `
			UPDATE crm_commissions
			SET status = 'approved', approved_at = NOW(), approved_by = $2, updated_at = NOW()
			WHERE id = $1`, id, approvedBy); err != nil {
			return err
		}
		out, err = r.GetCommission(ctx, id)
		return err
	})
	return out, err
}

// PayCommissions marks every id paid with payoutRef, or none of them. Unknown
// ids return pgx.ErrNoRows (wrapped, naming them); any id not approved returns
// ErrNotApproved naming the offenders.
func (r *Repository) PayCommissions(ctx context.Context, ids []string, payoutRef string) ([]Commission, error) {
	payoutRef = strings.TrimSpace(payoutRef)
	if payoutRef == "" {
		return nil, fmt.Errorf("%w: payout_ref is required", ErrInvalidInput)
	}
	uniq := make([]string, 0, len(ids))
	seen := map[string]bool{}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		uniq = append(uniq, id)
	}
	if len(uniq) == 0 {
		return nil, fmt.Errorf("%w: ids is required", ErrInvalidInput)
	}
	var missing []string
	valid := make([]string, 0, len(uniq))
	for _, id := range uniq {
		if isUUID(id) {
			valid = append(valid, id)
		} else {
			missing = append(missing, id)
		}
	}
	var out []Commission
	err := r.WithinTx(ctx, func(ctx context.Context) error {
		rows, err := r.db(ctx).Query(ctx, `
			SELECT id::text, status FROM crm_commissions
			WHERE id = ANY($1::uuid[]) ORDER BY id FOR UPDATE`, valid)
		if err != nil {
			return err
		}
		found := map[string]string{}
		for rows.Next() {
			var id, status string
			if err := rows.Scan(&id, &status); err != nil {
				rows.Close()
				return err
			}
			found[id] = status
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		var notApproved []string
		for _, id := range valid {
			status, ok := found[strings.ToLower(id)]
			switch {
			case !ok:
				missing = append(missing, id)
			case status != CommissionApproved:
				notApproved = append(notApproved, id+" ("+status+")")
			}
		}
		if len(missing) > 0 {
			return fmt.Errorf("commissions not found: %s: %w", strings.Join(missing, ", "), pgx.ErrNoRows)
		}
		if len(notApproved) > 0 {
			return fmt.Errorf("%w: %s", ErrNotApproved, strings.Join(notApproved, ", "))
		}
		if _, err := r.db(ctx).Exec(ctx, `
			UPDATE crm_commissions
			SET status = 'paid', paid_at = NOW(), payout_ref = $2, updated_at = NOW()
			WHERE id = ANY($1::uuid[])`, valid, payoutRef); err != nil {
			return err
		}
		rows, err = r.db(ctx).Query(ctx, `SELECT `+commissionCols+` FROM crm_commissions
			WHERE id = ANY($1::uuid[]) ORDER BY won_at DESC, id`, valid)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			c, err := scanCommission(rows)
			if err != nil {
				return err
			}
			out = append(out, c)
		}
		return rows.Err()
	})
	return out, err
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func isUUID(s string) bool {
	_, err := uuid.Parse(strings.TrimSpace(s))
	return err == nil
}

func nilIfBlank(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}

// jsonNumber accepts a JSON number (or a Go int, for in-process callers) or a
// numeric string.
func jsonNumber(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, !math.IsNaN(t) && !math.IsInf(t, 0)
	case int:
		return float64(t), true
	case int64:
		return float64(t), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	}
	return 0, false
}

// jsonDate accepts null/"" (=> nil), YYYY-MM-DD, or an RFC 3339 timestamp
// (its UTC date).
func jsonDate(v any) (*string, bool) {
	if v == nil {
		return nil, true
	}
	s, ok := v.(string)
	if !ok {
		return nil, false
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, true
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		d := t.Format("2006-01-02")
		return &d, true
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		d := t.UTC().Format("2006-01-02")
		return &d, true
	}
	return nil, false
}
