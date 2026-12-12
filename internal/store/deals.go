package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/iag/crm/backend/internal/models"
)

// dealColumns is the select list scanDeal reads, in order.
const dealColumns = `id, name, account_id, account_name, stage, probability, owner, currency, amount, amount_display,
		       description, source, dms_linked, close_date, notes, finance_ar_ref, attrs, created_at, updated_at,
		       next_step, next_step_due, forecast_category, lost_reason, won_at, lost_at, line_items`

func scanDeal(row pgx.Row) (models.Deal, error) {
	var d models.Deal
	var accountID *string
	var closeDate *time.Time
	var financeAR *string
	var attrs []byte
	var nextStepDue *time.Time
	var forecast *string
	var lineItems []byte
	err := row.Scan(
		&d.ID, &d.Name, &accountID, &d.Account, &d.Stage, &d.Probability, &d.Owner,
		&d.Currency, &d.Amount, &d.AmountDisplay, &d.Description, &d.Source, &d.DmsLinked,
		&closeDate, &d.Notes, &financeAR, &attrs, &d.CreatedAt, &d.UpdatedAt,
		&d.NextStep, &nextStepDue, &forecast, &d.LostReason, &d.WonAt, &d.LostAt, &lineItems,
	)
	d.Attrs = decodeAttrs(attrs)
	fillDealWorkspace(&d, nextStepDue, forecast, lineItems)
	if financeAR != nil {
		d.FinanceARRef = *financeAR
	}
	if err != nil {
		return d, err
	}
	if accountID != nil {
		d.AccountID = *accountID
	}
	d.CloseDate = closeDate
	d.AgeDays = int(time.Since(d.CreatedAt).Hours() / 24)
	if d.AmountDisplay == "" {
		d.AmountDisplay = formatAmount(d.Currency, d.Amount)
	}
	return d, nil
}

func formatAmount(currency string, amount float64) string {
	if currency == "UGX" {
		if amount >= 1_000_000 {
			return fmt.Sprintf("UGX %.0fM", amount/1_000_000)
		}
		return fmt.Sprintf("UGX %.0f", amount)
	}
	if amount >= 1000 {
		return fmt.Sprintf("$%.0fK", amount/1000)
	}
	return fmt.Sprintf("$%.0f", amount)
}

func (r *Repository) ListDeals(ctx context.Context, opts ListOpts) ([]models.Deal, int, error) {
	opts.Limit = clampLimit(opts.Limit)
	where := []string{"1=1"}
	args := []any{}
	i := 1
	where, args = applyScope(opts, "owner", where, args, &i)
	if opts.Owner != "" {
		where = append(where, fmt.Sprintf("owner = $%d", i))
		args = append(args, opts.Owner)
		i++
	}
	if opts.Stage != "" {
		where = append(where, fmt.Sprintf("stage = $%d", i))
		args = append(args, opts.Stage)
		i++
	}
	if opts.AccountID != "" {
		where = append(where, fmt.Sprintf("account_id = $%d", i))
		args = append(args, opts.AccountID)
		i++
	}
	whereSQL := strings.Join(where, " AND ")
	var total int
	if err := r.db(ctx).QueryRow(ctx, "SELECT COUNT(*)::int FROM crm_deals WHERE "+whereSQL, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	args = append(args, opts.Limit, opts.Offset)
	rows, err := r.db(ctx).Query(ctx, `
		SELECT `+dealColumns+`
		FROM crm_deals WHERE `+whereSQL+` ORDER BY updated_at DESC LIMIT $`+fmt.Sprint(i)+` OFFSET $`+fmt.Sprint(i+1), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []models.Deal
	for rows.Next() {
		d, err := scanDeal(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, d)
	}
	return out, total, rows.Err()
}

func (r *Repository) GetDeal(ctx context.Context, id string) (models.Deal, error) {
	row := r.db(ctx).QueryRow(ctx, `
		SELECT `+dealColumns+`
		FROM crm_deals WHERE id = $1
	`, id)
	return scanDeal(row)
}

type DealInput struct {
	Name          string     `json:"name"`
	Account       string     `json:"account"`
	AccountID     string     `json:"account_id"`
	Stage         string     `json:"stage"`
	Probability   int        `json:"probability"`
	Owner         string     `json:"owner"`
	Currency      string     `json:"currency"`
	Amount        float64    `json:"amount"`
	AmountDisplay string     `json:"amount_display"`
	Description   string     `json:"description"`
	Source        string     `json:"source"`
	DmsLinked     bool       `json:"dms_linked"`
	CloseDate     *time.Time `json:"close_date"`
	Notes         string     `json:"notes"`
	// Attrs carries client fields with no promoted column (linked sales order,
	// …). See db/migrations/0008_entity_attrs.sql.
	Attrs map[string]any `json:"attrs"`
	// Workspace fields (0023). Blank strings store NULL.
	NextStep         string     `json:"next_step"`
	NextStepDue      *time.Time `json:"next_step_due"`
	ForecastCategory string     `json:"forecast_category"`
	LostReason       string     `json:"lost_reason"`
	// LineItems, when non-empty, replace Amount with the sum of their totals.
	LineItems []DealLineItemInput `json:"line_items"`
}

// CreateDeal inserts a deal and writes its creation history in one
// transaction (trackDealWrite).
func (r *Repository) CreateDeal(ctx context.Context, in DealInput) (models.Deal, error) {
	return r.trackDealWrite(ctx, "", func(ctx context.Context, _ *models.Deal) (models.Deal, error) {
		return r.createDealRow(ctx, in)
	})
}

func (r *Repository) createDealRow(ctx context.Context, in DealInput) (models.Deal, error) {
	items, itemsTotal, err := NormalizeDealLineItems(in.LineItems, r.NewID)
	if err != nil {
		return models.Deal{}, err
	}
	if len(items) > 0 {
		// The breakdown is authoritative; a client-sent amount is ignored.
		in.Amount = itemsTotal
	}
	id := r.NewID()
	accountID := in.AccountID
	accountName := in.Account
	if accountID == "" && accountName != "" {
		aid, err := r.resolveAccountID(ctx, accountName)
		if err != nil {
			return models.Deal{}, err
		}
		accountID = aid
	}
	if in.Stage == "" {
		in.Stage = models.DealStageLead
	}
	if in.Currency == "" {
		in.Currency = "USD"
	}
	if in.Probability == 0 {
		in.Probability = stageDefaultProbability(in.Stage)
	}
	if in.AmountDisplay == "" {
		in.AmountDisplay = formatAmount(in.Currency, in.Amount)
	}
	now := time.Now().UTC()
	// A deal created already won (or lost) is closed now: won_at / lost_at were
	// left NULL here, so it never showed in won-in-period reads and the
	// commission accrual on feat/commissions fell back to updated_at.
	var wonAt, lostAt *time.Time
	switch in.Stage {
	case models.DealStageWon:
		wonAt = &now
	case models.DealStageLost:
		lostAt = &now
	}
	_, err = r.db(ctx).Exec(ctx, `
		INSERT INTO crm_deals (
			id, name, account_id, account_name, stage, probability, owner, currency, amount, amount_display,
			description, source, dms_linked, close_date, notes, attrs, created_at, updated_at,
			next_step, next_step_due, forecast_category, lost_reason, won_at, lost_at, line_items
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$17,$18,$19,$20,$21,$22,$23,$24)
	`, id, in.Name, nullStr(accountID), accountName, in.Stage, in.Probability, in.Owner,
		in.Currency, in.Amount, in.AmountDisplay, in.Description, in.Source, in.DmsLinked, in.CloseDate, in.Notes,
		encodeAttrs(in.Attrs), now,
		nullStr(strings.TrimSpace(in.NextStep)), in.NextStepDue, nullStr(strings.TrimSpace(in.ForecastCategory)),
		nullStr(strings.TrimSpace(in.LostReason)), wonAt, lostAt, encodeLineItems(items))
	if err != nil {
		return models.Deal{}, err
	}
	return r.afterDealWrite(ctx, id) // commission accrual hook (commissions.go)
}

func stageDefaultProbability(stage string) int {
	switch stage {
	case models.DealStageLead:
		return 18
	case models.DealStageQualified:
		return 38
	case models.DealStageProposal:
		return 58
	case models.DealStageNegotiation:
		return 75
	case models.DealStageWon:
		return 100
	default:
		return 20
	}
}

// PatchDeal applies a sparse patch and writes the change history in the same
// transaction (trackDealWrite).
func (r *Repository) PatchDeal(ctx context.Context, id string, patch map[string]any) (models.Deal, error) {
	return r.trackDealWrite(ctx, id, func(ctx context.Context, before *models.Deal) (models.Deal, error) {
		if err := r.prepareDealPatch(patch, before); err != nil {
			return models.Deal{}, err
		}
		return r.patchDealRow(ctx, id, patch)
	})
}

func (r *Repository) patchDealRow(ctx context.Context, id string, patch map[string]any) (models.Deal, error) {
	sets := []string{"updated_at = NOW()"}
	args := []any{}
	i := 1
	add := func(col string, val any) {
		sets = append(sets, fmt.Sprintf("%s = $%d", col, i))
		args = append(args, val)
		i++
	}
	for k, col := range map[string]string{
		"name": "name", "account": "account_name", "stage": "stage", "owner": "owner",
		"currency": "currency", "description": "description", "source": "source", "notes": "notes",
		"amount_display": "amount_display",
	} {
		if v, ok := patch[k].(string); ok {
			add(col, v)
		}
	}
	if v, ok := patch["probability"].(float64); ok {
		add("probability", int(v))
	}
	if v, ok := patch["amount"].(float64); ok {
		add("amount", v)
	}
	if v, ok := patch["dms_linked"].(bool); ok {
		add("dms_linked", v)
	}
	// Workspace fields (0023): null or "" clears. Values were validated by the
	// handler and normalised by prepareDealPatch.
	for _, col := range []string{"next_step", "forecast_category", "lost_reason"} {
		if v, ok := patch[col]; ok {
			add(col, patchText(v))
		}
	}
	if v, ok := patch["next_step_due"]; ok {
		add("next_step_due", parsePatchTime(v))
	}
	if v, ok := patch["line_items"].([]models.DealLineItem); ok {
		add("line_items", encodeLineItems(v))
	}
	// close_date was create-only: a deal's expected close could be set once and
	// never corrected, and the UI's edit form silently discarded it.
	if v, ok := patch["close_date"]; ok {
		add("close_date", parsePatchTime(v))
	}
	if attrs, ok := patchAttrs(patch); ok {
		sets = append(sets, attrs.SetExpr(i))
		args = append(args, attrs.Arg())
		i++
	}
	// Stamp the close date when a plain PATCH moves the deal to won or lost.
	//
	// won_at / lost_at used to be written only by SetDealStage, and the clients
	// do not use it: a PATCH carrying {"stage":"won"} already books the finance
	// AR reference through finalizeDealWon, so nothing pushed anyone toward the
	// dedicated verb. The column was left NULL, and PipelineSummary computes
	// velocity as AVG(COALESCE(won_at, NOW()) - created_at) — so a deal closed
	// this way kept ageing for ever and dragged the reported sales cycle up with
	// it, silently and permanently.
	//
	// Set on the way in and cleared on the way out, so a deal reopened from won
	// back to negotiation does not keep a close date for a close that no longer
	// happened. COALESCE keeps the original timestamp on a re-save that leaves
	// the deal won: the date a deal closed does not change because someone
	// corrected its description afterwards.
	if v, ok := patch["stage"].(string); ok {
		switch v {
		case models.DealStageWon:
			sets = append(sets, "won_at = COALESCE(won_at, NOW())", "lost_at = NULL")
		case models.DealStageLost:
			sets = append(sets, "lost_at = COALESCE(lost_at, NOW())", "won_at = NULL")
		default:
			sets = append(sets, "won_at = NULL", "lost_at = NULL")
		}
	}
	// Re-point the foreign key when the account changes. `account` writes
	// account_name only, so moving a deal to another customer left account_id on
	// the previous account — and account_id is what /accounts/:id/360, the
	// pipeline board and every rollup actually join on. The display name said one
	// thing and the graph said another, which is worse than either being wrong on
	// its own because the screen looks correct.
	//
	// An unresolvable name clears the id rather than keeping the stale one: the
	// deal is then honestly unlinked, which is what CreateDeal already does with
	// a name that matches no account.
	if v, ok := patch["account"].(string); ok {
		accountID, err := r.resolveAccountID(ctx, v)
		if err != nil {
			return models.Deal{}, err
		}
		add("account_id", nullStr(accountID))
	}
	if len(sets) == 1 {
		return r.GetDeal(ctx, id)
	}
	args = append(args, id)
	_, err := r.db(ctx).Exec(ctx, `UPDATE crm_deals SET `+strings.Join(sets, ", ")+` WHERE id = $`+fmt.Sprint(i), args...)
	if err != nil {
		return models.Deal{}, err
	}
	return r.afterDealWrite(ctx, id) // commission accrual hook (commissions.go)
}

// SetDealStage moves a deal to stage and writes the change history in the same
// transaction (trackDealWrite). POST /deals/:id/won and /deals/:id/lost come
// through here too.
func (r *Repository) SetDealStage(ctx context.Context, id, stage string) (models.Deal, error) {
	return r.trackDealWrite(ctx, id, func(ctx context.Context, _ *models.Deal) (models.Deal, error) {
		return r.setDealStageRow(ctx, id, stage)
	})
}

func (r *Repository) setDealStageRow(ctx context.Context, id, stage string) (models.Deal, error) {
	prob := stageDefaultProbability(stage)
	// Same close-stamp rules as PatchDeal. Inside the UPDATE the bare `stage`
	// is the row's previous stage, so a repeated won keeps the original won_at
	// (it was overwritten with NOW() on every call) and a reopen clears both.
	var extra string
	switch stage {
	case models.DealStageWon:
		extra = ", won_at = CASE WHEN stage = 'won' THEN COALESCE(won_at, NOW()) ELSE NOW() END, lost_at = NULL"
	case models.DealStageLost:
		extra = ", lost_at = CASE WHEN stage = 'lost' THEN COALESCE(lost_at, NOW()) ELSE NOW() END, won_at = NULL"
	default:
		extra = ", won_at = NULL, lost_at = NULL"
	}
	_, err := r.db(ctx).Exec(ctx, `
		UPDATE crm_deals SET stage = $2, probability = $3, updated_at = NOW()`+extra+` WHERE id = $1
	`, id, stage, prob)
	if err != nil {
		return models.Deal{}, err
	}
	return r.afterDealWrite(ctx, id) // commission accrual hook (commissions.go)
}

func (r *Repository) PipelineBoard(ctx context.Context, owner string) ([]models.PipelineColumn, error) {
	labels := map[string]string{
		models.DealStageLead:        "Lead",
		models.DealStageQualified:   "Qualified",
		models.DealStageProposal:    "Proposal",
		models.DealStageNegotiation: "Negotiation",
		models.DealStageWon:         "Won",
	}
	var cols []models.PipelineColumn
	for _, stage := range []string{
		models.DealStageLead, models.DealStageQualified, models.DealStageProposal, models.DealStageNegotiation,
	} {
		opts := ListOpts{Limit: 100, Stage: stage, Owner: owner}
		deals, _, err := r.ListDeals(ctx, opts)
		if err != nil {
			return nil, err
		}
		var weighted float64
		for _, d := range deals {
			weighted += d.Amount * float64(d.Probability) / 100
		}
		cols = append(cols, models.PipelineColumn{
			Stage:       stage,
			Label:       labels[stage],
			Count:       len(deals),
			WeightedSum: weighted,
			Deals:       deals,
		})
	}
	return cols, nil
}

func (r *Repository) PipelineSummary(ctx context.Context) (map[string]any, error) {
	row := r.db(ctx).QueryRow(ctx, `
		SELECT
			COUNT(*)::int,
			COALESCE(SUM(amount * probability / 100.0), 0),
			COALESCE(AVG(amount), 0),
			COALESCE(AVG(EXTRACT(EPOCH FROM (COALESCE(won_at, NOW()) - created_at)) / 86400), 0)
		FROM crm_deals WHERE stage NOT IN ('lost')
	`)
	var count int
	var weighted, avgDeal, avgDays float64
	if err := row.Scan(&count, &weighted, &avgDeal, &avgDays); err != nil {
		return nil, err
	}
	var won, closed int
	_ = r.db(ctx).QueryRow(ctx, `SELECT COUNT(*) FILTER (WHERE stage = 'won'), COUNT(*) FILTER (WHERE stage IN ('won','lost')) FROM crm_deals`).Scan(&won, &closed)
	winRate := 0.0
	if closed > 0 {
		winRate = float64(won) / float64(closed) * 100
	}
	return map[string]any{
		"deal_count":        count,
		"pipeline_weighted": weighted,
		"avg_deal_size":     avgDeal,
		"velocity_days":     int(avgDays),
		"win_rate":          winRate,
	}, nil
}

// DealForecast sums the open pipeline expected to close within the horizon.
func (r *Repository) DealForecast(ctx context.Context, horizonDays int) (map[string]any, error) {
	var count int
	var expected, committed float64
	err := r.db(ctx).QueryRow(ctx, `
		SELECT
			COUNT(*)::int,
			COALESCE(SUM(amount * probability / 100.0), 0)::float8,
			COALESCE(SUM(CASE WHEN stage IN ('proposal','negotiation') THEN amount ELSE 0 END), 0)::float8
		FROM crm_deals
		WHERE stage NOT IN ('won','lost')
		  AND close_date IS NOT NULL
		  AND close_date <= NOW() + ($1 || ' days')::interval
	`, fmt.Sprint(horizonDays)).Scan(&count, &expected, &committed)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"horizon_days": horizonDays,
		"deal_count":   count,
		"expected":     expected,
		"committed":    committed,
	}, nil
}
