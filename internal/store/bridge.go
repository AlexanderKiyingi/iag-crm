package store

import (
	"context"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
)

func (r *Repository) ListBridgeStreams(ctx context.Context) ([]map[string]any, error) {
	rows, err := r.db(ctx).Query(ctx, `SELECT id, name, direction, status, last_sync_at, record_count FROM crm_bridge_streams ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var id, name, dir, status string
		var last *time.Time
		var count int
		if err := rows.Scan(&id, &name, &dir, &status, &last, &count); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{
			"id": id, "name": name, "direction": dir, "status": status,
			"last_sync_at": last, "record_count": count,
		})
	}
	return out, rows.Err()
}

func (r *Repository) AssignPendingImport(ctx context.Context, id, owner string) (map[string]any, error) {
	tag, err := r.db(ctx).Exec(ctx, `
		UPDATE crm_bridge_pending_imports
		SET assigned_owner = $2, status = 'assigned'
		WHERE id = $1 AND status = 'pending'
	`, id, owner)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, pgx.ErrNoRows
	}
	row := r.db(ctx).QueryRow(ctx, `
		SELECT id, dms_outlet_id, channel, beat, assigned_owner, status, created_at
		FROM crm_bridge_pending_imports WHERE id = $1
	`, id)
	var pid, outlet, channel, beat, assigned, status string
	var created time.Time
	if err := row.Scan(&pid, &outlet, &channel, &beat, &assigned, &status, &created); err != nil {
		return nil, err
	}
	return map[string]any{
		"id": pid, "dms_outlet_id": outlet, "channel": channel, "beat": beat,
		"assigned_owner": assigned, "status": status, "created_at": created,
	}, nil
}

func (r *Repository) ListPendingImports(ctx context.Context) ([]map[string]any, int, error) {
	var total int
	_ = r.db(ctx).QueryRow(ctx, `SELECT COUNT(*)::int FROM crm_bridge_pending_imports WHERE status = 'pending'`).Scan(&total)
	rows, err := r.db(ctx).Query(ctx, `
		SELECT id, dms_outlet_id, channel, beat, assigned_owner, status, created_at
		FROM crm_bridge_pending_imports WHERE status = 'pending' ORDER BY created_at DESC LIMIT 50
	`)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var id, outlet, channel, beat, owner, status string
		var created time.Time
		if err := rows.Scan(&id, &outlet, &channel, &beat, &owner, &status, &created); err != nil {
			return nil, 0, err
		}
		out = append(out, map[string]any{
			"id": id, "dms_outlet_id": outlet, "channel": channel, "beat": beat,
			"assigned_owner": owner, "status": status, "created_at": created,
		})
	}
	return out, total, nil
}

func (r *Repository) ListFieldMappings(ctx context.Context) ([]map[string]any, error) {
	rows, err := r.db(ctx).Query(ctx, `SELECT id, stream_id, dms_field, crm_field, transform FROM crm_bridge_field_mappings ORDER BY stream_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var id, stream, dms, crm, transform string
		if err := rows.Scan(&id, &stream, &dms, &crm, &transform); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{
			"id": id, "stream_id": stream, "dms_field": dms, "crm_field": crm, "transform": transform,
		})
	}
	return out, rows.Err()
}

func (r *Repository) ListSyncLog(ctx context.Context, limit int) ([]map[string]any, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := r.db(ctx).Query(ctx, `
		SELECT id, stream_id, level, message, created_at FROM crm_bridge_sync_log ORDER BY created_at DESC LIMIT $1
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var id, stream, level, msg string
		var created time.Time
		if err := rows.Scan(&id, &stream, &level, &msg, &created); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{
			"id": id, "stream_id": stream, "level": level, "message": msg, "created_at": created,
		})
	}
	return out, rows.Err()
}

func (r *Repository) ListOutlets(ctx context.Context, opts ListOpts) ([]map[string]any, int, error) {
	return r.listGeneric(ctx, "crm_outlets", opts, "name, dms_ref, city, segment, health, owner")
}

func (r *Repository) GetOutlet(ctx context.Context, id string) (map[string]any, error) {
	return r.GetGenericRow(ctx, "crm_outlets", "name, dms_ref, city, segment, health, owner", id)
}

func (r *Repository) GetOutlet360(ctx context.Context, id string) (map[string]any, error) {
	row := r.db(ctx).QueryRow(ctx, `
		SELECT o.id, o.name, o.dms_ref, o.city, o.segment, o.health, o.owner, a.name
		FROM crm_outlets o
		LEFT JOIN crm_accounts a ON a.id = o.account_id
		WHERE o.id = $1 OR o.dms_ref = $1
	`, id)
	var oid, name, dms, city, segment, owner, account string
	var health int
	if err := row.Scan(&oid, &name, &dms, &city, &segment, &health, &owner, &account); err != nil {
		return nil, err
	}
	out := map[string]any{
		"id": oid, "name": name, "dms_ref": dms, "city": city, "segment": segment,
		"health": health, "owner": owner, "account": account,
	}
	tickets, _, _ := r.listGeneric(ctx, "crm_tickets", ListOpts{Limit: 5, Search: name}, "subject, status, priority, sla_due_at")
	out["tickets"] = tickets
	loyalty, _, _ := r.listGeneric(ctx, "crm_loyalty_outlets", ListOpts{Limit: 1, Search: dms}, "name, tier_id, points, status")
	if len(loyalty) > 0 {
		out["loyalty"] = loyalty[0]
	} else {
		out["loyalty"] = map[string]any{"tier": "—", "points": 0}
	}
	out["orders"] = []map[string]any{}
	return out, nil
}

func (r *Repository) ListExportCustomers(ctx context.Context, opts ListOpts) ([]map[string]any, int, error) {
	return r.listGeneric(ctx, "crm_export_customers", opts, "name, country, currency, incoterms, credit_limit, erp_ref, status")
}

func (r *Repository) CreateExportCustomer(ctx context.Context, in map[string]any) (map[string]any, error) {
	id := r.NewID()
	_, err := r.db(ctx).Exec(ctx, `
		INSERT INTO crm_export_customers (id, name, country, currency, incoterms, credit_limit, erp_ref, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,NOW(),NOW())
	`, id, str(in, "name"), str(in, "country"), str(in, "currency"), str(in, "incoterms"), num(in, "credit_limit"), str(in, "erp_ref"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": id}, nil
}

func (r *Repository) ListLoyaltyTiers(ctx context.Context) ([]map[string]any, error) {
	rows, err := r.db(ctx).Query(ctx, `SELECT id, name, min_points, benefits, multiplier FROM crm_loyalty_tiers ORDER BY min_points`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var id, name, benefits string
		var minPts int
		var mult float64
		if err := rows.Scan(&id, &name, &minPts, &benefits, &mult); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"id": id, "name": name, "min_points": minPts, "benefits": benefits, "multiplier": mult})
	}
	return out, rows.Err()
}

func (r *Repository) ListLoyaltyOutlets(ctx context.Context, opts ListOpts) ([]map[string]any, int, error) {
	return r.listGeneric(ctx, "crm_loyalty_outlets", opts, "name, dms_ref, tier_id, points, status")
}

func (r *Repository) CreateLoyaltyPromotion(ctx context.Context, in map[string]any) (map[string]any, error) {
	id := r.NewID()
	_, err := r.db(ctx).Exec(ctx, `
		INSERT INTO crm_loyalty_promotions (id, name, tier_id, discount, status, created_at)
		VALUES ($1,$2,$3,$4,'draft',NOW())
	`, id, str(in, "name"), str(in, "tier_id"), str(in, "discount"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": id}, nil
}

// RetentionCurrency is the currency net revenue retention is reported in.
// Deals carry their own currency and the service holds no exchange rates, so
// revenue in different currencies cannot be summed; the headline figure uses
// USD (the deals' default currency and the unit of at_risk_exposure_usd) and
// every currency present is broken out in net_revenue_retention_by_currency.
const RetentionCurrency = "USD"

// CurrencyRetention is net revenue retention for one deal currency.
type CurrencyRetention struct {
	Currency       string   `json:"currency"`
	Accounts       int      `json:"accounts"`
	PriorRevenue   float64  `json:"prior_revenue"`
	CurrentRevenue float64  `json:"current_revenue"`
	NRR            *float64 `json:"net_revenue_retention"`
}

// InsightsSummary is InsightsSummaryAt for now.
func (r *Repository) InsightsSummary(ctx context.Context, scopeOwner string) (map[string]any, error) {
	return r.InsightsSummaryAt(ctx, scopeOwner, time.Now())
}

// InsightsSummaryAt reports the insights headline figures as of `now`.
//
// Retention compares two trailing windows of won deals (stage 'won', dated by
// won_at, with an account): current = (now-12 months, now] and
// prior = (now-24 months, now-12 months].
//
// net_revenue_retention: for the accounts with won revenue in the prior
// window, their won revenue in the current window divided by their won revenue
// in the prior window, as a percentage (in RetentionCurrency; see
// net_revenue_retention_by_currency for the others). Accounts new in the
// current window do not count; expansion can take it above 100.
//
// cohort_retention (logo retention): the share of accounts with at least one
// won deal in the prior window that have at least one in the current window,
// as a percentage.
//
// win_rate: won / (won + lost) over all closed deals, as a percentage.
//
// Each is null when there is nothing to divide by, never 0. `nrr` mirrors
// net_revenue_retention for clients written against the old key.
//
// scopeOwner, when set (a sales rep), limits the deals to those the rep owns
// and the at-risk accounts to those the rep owns.
func (r *Repository) InsightsSummaryAt(ctx context.Context, scopeOwner string, now time.Time) (map[string]any, error) {
	db := r.db(ctx)
	var atRisk int
	var exposure float64
	if err := db.QueryRow(ctx, `
		SELECT COUNT(*)::int FROM crm_accounts
		 WHERE status IN ('risk','nurture') AND ($1::text = '' OR owner = $1)
	`, scopeOwner).Scan(&atRisk); err != nil {
		return nil, err
	}
	if err := db.QueryRow(ctx, `
		SELECT COALESCE(SUM(d.amount), 0)::float8 FROM crm_deals d
		JOIN crm_accounts a ON a.id = d.account_id
		WHERE a.status IN ('risk','nurture') AND d.stage NOT IN ('won','lost')
		  AND ($1::text = '' OR d.owner = $1)
	`, scopeOwner).Scan(&exposure); err != nil {
		return nil, err
	}

	var won, closed int
	if err := db.QueryRow(ctx, `
		SELECT COUNT(*) FILTER (WHERE stage = 'won')::int, COUNT(*)::int
		  FROM crm_deals WHERE stage IN ('won','lost') AND ($1::text = '' OR owner = $1)
	`, scopeOwner).Scan(&won, &closed); err != nil {
		return nil, err
	}

	now = now.UTC()
	split := now.AddDate(-1, 0, 0)
	from := now.AddDate(-2, 0, 0)

	// One row per (account, currency) with won revenue in either window.
	const perAccount = `
		SELECT account_id, currency,
		       COALESCE(SUM(amount) FILTER (WHERE won_at <= $3), 0) AS prior_rev,
		       COALESCE(SUM(amount) FILTER (WHERE won_at >  $3), 0) AS cur_rev,
		       bool_or(won_at <= $3) AS in_prior,
		       bool_or(won_at >  $3) AS in_cur
		  FROM crm_deals
		 WHERE stage = 'won' AND won_at IS NOT NULL AND account_id IS NOT NULL
		   AND won_at > $2 AND won_at <= $4
		   AND ($1::text = '' OR owner = $1)
		 GROUP BY account_id, currency`

	byCurrency := []CurrencyRetention{}
	rows, err := db.Query(ctx, `
		SELECT currency, COUNT(*)::int, SUM(prior_rev)::float8, SUM(cur_rev)::float8
		  FROM (`+perAccount+`) a
		 WHERE prior_rev > 0
		 GROUP BY currency ORDER BY currency
	`, scopeOwner, from, split, now)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var x CurrencyRetention
		if err := rows.Scan(&x.Currency, &x.Accounts, &x.PriorRevenue, &x.CurrentRevenue); err != nil {
			rows.Close()
			return nil, err
		}
		x.NRR = percent(x.CurrentRevenue, x.PriorRevenue)
		byCurrency = append(byCurrency, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	head := CurrencyRetention{Currency: RetentionCurrency}
	for _, x := range byCurrency {
		if x.Currency == RetentionCurrency {
			head = x
		}
	}

	// Logo retention counts accounts, so currency does not matter.
	var priorAccounts, retained, newAccounts int
	if err := db.QueryRow(ctx, `
		SELECT COUNT(*) FILTER (WHERE in_prior)::int,
		       COUNT(*) FILTER (WHERE in_prior AND in_cur)::int,
		       COUNT(*) FILTER (WHERE in_cur AND NOT in_prior)::int
		  FROM (SELECT account_id, bool_or(in_prior) AS in_prior, bool_or(in_cur) AS in_cur
		          FROM (`+perAccount+`) a GROUP BY account_id) acct
	`, scopeOwner, from, split, now).Scan(&priorAccounts, &retained, &newAccounts); err != nil {
		return nil, err
	}

	logo := percent(float64(retained), float64(priorAccounts))
	return map[string]any{
		"churn_risk_accounts":  atRisk,
		"at_risk_exposure_usd": exposure,

		"win_rate":     percent(float64(won), float64(closed)),
		"won_deals":    won,
		"closed_deals": closed,

		"net_revenue_retention":             head.NRR,
		"net_revenue_retention_currency":    RetentionCurrency,
		"net_revenue_retention_by_currency": byCurrency,
		"nrr_accounts":                      head.Accounts,
		"nrr_prior_revenue":                 head.PriorRevenue,
		"nrr_current_revenue":               head.CurrentRevenue,

		"cohort_retention":      logo,
		"prior_window_accounts": priorAccounts,
		"retained_accounts":     retained,
		"new_accounts":          newAccounts,

		"retention_window": map[string]any{
			"prior_from":   from,
			"prior_to":     split,
			"current_from": split,
			"current_to":   now,
		},

		// Deprecated alias kept for existing clients; same value as
		// net_revenue_retention (it used to be the win rate).
		"nrr": head.NRR,
	}, nil
}

// percent is num/den as a percentage rounded to one decimal, or nil when den
// is zero (no basis for the figure, which is not the same as 0%).
func percent(num, den float64) *float64 {
	if den == 0 {
		return nil
	}
	v := math.Round(num/den*1000) / 10
	return &v
}

func (r *Repository) AISuggestions(ctx context.Context) ([]map[string]any, error) {
	rows, err := r.db(ctx).Query(ctx, `
		SELECT id, name, account_name, stage, amount FROM crm_deals
		WHERE stage IN ('negotiation','proposal') ORDER BY amount DESC LIMIT 5
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	priority := []string{"high", "medium", "low"}
	i := 0
	for rows.Next() {
		var id, name, account, stage string
		var amount float64
		if err := rows.Scan(&id, &name, &account, &stage, &amount); err != nil {
			return nil, err
		}
		p := priority[i%len(priority)]
		out = append(out, map[string]any{
			"type": "deal_risk", "title": "Follow up: " + name, "deal_id": id,
			"account": account, "stage": stage, "priority": p,
		})
		i++
	}
	return out, rows.Err()
}
