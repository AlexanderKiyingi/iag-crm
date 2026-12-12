package store

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/iag/crm/backend/internal/models"
)

// Deal workspace fields and change history (db/migrations/0023).
//
// Every deal write — CreateDeal, PatchDeal, SetDealStage, and through it
// POST /deals/:id/won and /deals/:id/lost, and lead conversion, which calls
// CreateDeal — runs inside trackDealWrite. It locks and snapshots the deal,
// runs the write, re-reads the deal and appends one crm_deal_history row per
// tracked field that changed, all in one transaction (WithinTx joins the
// caller's transaction when there is one).

// trackedDealFields are the fields written to crm_deal_history, in the order
// a single write records them.
var trackedDealFields = []string{"stage", "amount", "currency", "close_date", "probability", "forecast_category", "owner"}

type actorKey struct{}

// WithActor returns ctx carrying the display name recorded as changed_by on
// deal history rows. The router sets it from the token for every /v1 request.
func WithActor(ctx context.Context, actor string) context.Context {
	return context.WithValue(ctx, actorKey{}, actor)
}

func actorFrom(ctx context.Context) string {
	if v, ok := ctx.Value(actorKey{}).(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return "system"
}

// trackDealWrite runs write between a locked snapshot of the deal (nil when id
// is "", i.e. a create) and a re-read, and records what changed. It also drops
// lost_reason from any deal that is no longer lost, so a reopened deal does not
// carry the reason for a loss that no longer stands.
func (r *Repository) trackDealWrite(ctx context.Context, id string,
	write func(ctx context.Context, before *models.Deal) (models.Deal, error),
) (models.Deal, error) {
	var out models.Deal
	err := r.WithinTx(ctx, func(ctx context.Context) error {
		var before *models.Deal
		if id != "" {
			b, err := scanDeal(r.db(ctx).QueryRow(ctx,
				`SELECT `+dealColumns+` FROM crm_deals WHERE id = $1 FOR UPDATE`, id))
			if err != nil {
				return err
			}
			before = &b
		}
		after, err := write(ctx, before)
		if err != nil {
			return err
		}
		if after.Stage != models.DealStageLost && after.LostReason != nil {
			if _, err := r.db(ctx).Exec(ctx,
				`UPDATE crm_deals SET lost_reason = NULL WHERE id = $1`, after.ID); err != nil {
				return err
			}
			after.LostReason = nil
		}
		if err := r.recordDealHistory(ctx, before, after); err != nil {
			return err
		}
		out = after
		return nil
	})
	return out, err
}

// dealTrackedValue is the history value of one tracked field: numbers stay
// numbers, close_date is "YYYY-MM-DD", and an unset close date is nil.
func dealTrackedValue(d models.Deal, field string) any {
	switch field {
	case "stage":
		return d.Stage
	case "amount":
		return d.Amount
	case "currency":
		return d.Currency
	case "close_date":
		if d.CloseDate == nil {
			return nil
		}
		return d.CloseDate.UTC().Format("2006-01-02")
	case "probability":
		return d.Probability
	case "forecast_category":
		return d.ForecastCategory
	case "owner":
		return d.Owner
	}
	return nil
}

func (r *Repository) recordDealHistory(ctx context.Context, before *models.Deal, after models.Deal) error {
	at := time.Now().UTC()
	actor := actorFrom(ctx)
	for _, f := range trackedDealFields {
		to := dealTrackedValue(after, f)
		var from any
		if before != nil {
			from = dealTrackedValue(*before, f)
			if jsonEqual(from, to) {
				continue
			}
		} else if to == nil || to == "" {
			// Creation records the fields that were given a value.
			continue
		}
		fromJSON, err := json.Marshal(from)
		if err != nil {
			return err
		}
		toJSON, err := json.Marshal(to)
		if err != nil {
			return err
		}
		if before == nil {
			fromJSON = nil // SQL NULL: there was no previous value
		}
		if _, err := r.db(ctx).Exec(ctx, `
			INSERT INTO crm_deal_history (id, deal_id, field, from_value, to_value, changed_by, changed_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			r.NewID(), after.ID, f, fromJSON, toJSON, actor, at); err != nil {
			return fmt.Errorf("record deal history: %w", err)
		}
	}
	return nil
}

func jsonEqual(a, b any) bool {
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return string(ja) == string(jb)
}

// ListDealHistory returns a deal's change rows, newest first. Rows written by
// the same write share changed_at and are ordered by field.
func (r *Repository) ListDealHistory(ctx context.Context, dealID string) ([]models.DealHistoryEntry, error) {
	rows, err := r.db(ctx).Query(ctx, `
		SELECT changed_at, changed_by, field, from_value, to_value
		FROM crm_deal_history WHERE deal_id = $1
		ORDER BY changed_at DESC, field`, dealID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []models.DealHistoryEntry{}
	for rows.Next() {
		var e models.DealHistoryEntry
		var from, to []byte
		if err := rows.Scan(&e.ChangedAt, &e.ChangedBy, &e.Field, &from, &to); err != nil {
			return nil, err
		}
		e.From = decodeJSONValue(from)
		e.To = decodeJSONValue(to)
		out = append(out, e)
	}
	return out, rows.Err()
}

func decodeJSONValue(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	var v any
	if json.Unmarshal(b, &v) != nil {
		return nil
	}
	return v
}

// MarkDealLost moves the deal to lost through SetDealStage — the same path and
// transaction every stage change takes, so the history row and any stage hook
// (the commission reversal on feat/commissions hangs off setDealStageRow's
// return) fire exactly as for PATCH /deals/:id/stage — then stores the reason.
// lost_at keeps its first value when the deal was already lost.
func (r *Repository) MarkDealLost(ctx context.Context, id, reason string) (models.Deal, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return models.Deal{}, fmt.Errorf("%w: reason is required", ErrInvalidInput)
	}
	var out models.Deal
	err := r.WithinTx(ctx, func(ctx context.Context) error {
		if _, err := r.SetDealStage(ctx, id, models.DealStageLost); err != nil {
			return err
		}
		if _, err := r.db(ctx).Exec(ctx,
			`UPDATE crm_deals SET lost_reason = $2 WHERE id = $1`, id, reason); err != nil {
			return err
		}
		var err error
		out, err = r.GetDeal(ctx, id)
		return err
	})
	return out, err
}

// deriveForecastCategory is the category of a deal nobody categorised: closed
// for won/lost, then by probability — commit from 70, best_case from 40,
// pipeline below.
func deriveForecastCategory(stage string, probability int) string {
	switch {
	case stage == models.DealStageWon || stage == models.DealStageLost:
		return models.ForecastClosed
	case probability >= 70:
		return models.ForecastCommit
	case probability >= 40:
		return models.ForecastBestCase
	default:
		return models.ForecastPipeline
	}
}

// fillDealWorkspace completes the computed workspace fields after a scan.
func fillDealWorkspace(d *models.Deal, nextStepDue *time.Time, forecast *string, lineItems []byte) {
	if nextStepDue != nil {
		s := nextStepDue.UTC().Format("2006-01-02")
		d.NextStepDue = &s
	}
	if forecast != nil && *forecast != "" {
		d.ForecastCategory = *forecast
		d.ForecastCategorySet = true
	} else {
		d.ForecastCategory = deriveForecastCategory(d.Stage, d.Probability)
	}
	switch {
	case d.WonAt != nil:
		d.ClosedAt = d.WonAt
	case d.LostAt != nil:
		d.ClosedAt = d.LostAt
	}
	d.LineItems = []models.DealLineItem{}
	if len(lineItems) > 0 {
		_ = json.Unmarshal(lineItems, &d.LineItems)
		if d.LineItems == nil {
			d.LineItems = []models.DealLineItem{}
		}
	}
}

// DealLineItemInput is a line item as a client sends it. id is optional (the
// server assigns one) and total is ignored (the server computes it).
type DealLineItemInput struct {
	ID          string  `json:"id"`
	Product     string  `json:"product"`
	Description string  `json:"description"`
	Quantity    float64 `json:"quantity"`
	UnitPrice   float64 `json:"unit_price"`
	DiscountPct float64 `json:"discount_pct"`
	TermMonths  *int    `json:"term_months"`
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

// NormalizeDealLineItems validates line items, assigns missing ids and
// computes each total and their sum. Errors wrap ErrInvalidInput.
func NormalizeDealLineItems(in []DealLineItemInput, newID func() string) ([]models.DealLineItem, float64, error) {
	out := make([]models.DealLineItem, 0, len(in))
	var sum float64
	for i, it := range in {
		switch {
		case it.Quantity < 0 || math.IsNaN(it.Quantity) || math.IsInf(it.Quantity, 0):
			return nil, 0, fmt.Errorf("%w: line_items[%d].quantity must be >= 0", ErrInvalidInput, i)
		case it.UnitPrice < 0 || math.IsNaN(it.UnitPrice) || math.IsInf(it.UnitPrice, 0):
			return nil, 0, fmt.Errorf("%w: line_items[%d].unit_price must be >= 0", ErrInvalidInput, i)
		case it.DiscountPct < 0 || it.DiscountPct > 100 || math.IsNaN(it.DiscountPct):
			return nil, 0, fmt.Errorf("%w: line_items[%d].discount_pct must be between 0 and 100", ErrInvalidInput, i)
		case it.TermMonths != nil && *it.TermMonths < 0:
			return nil, 0, fmt.Errorf("%w: line_items[%d].term_months must be >= 0", ErrInvalidInput, i)
		}
		id := strings.TrimSpace(it.ID)
		if id == "" {
			id = newID()
		}
		total := round2(it.Quantity * it.UnitPrice * (1 - it.DiscountPct/100))
		out = append(out, models.DealLineItem{
			ID:          id,
			Product:     strings.TrimSpace(it.Product),
			Description: strings.TrimSpace(it.Description),
			Quantity:    it.Quantity,
			UnitPrice:   it.UnitPrice,
			DiscountPct: it.DiscountPct,
			TermMonths:  it.TermMonths,
			Total:       total,
		})
		sum += total
	}
	return out, round2(sum), nil
}

func encodeLineItems(items []models.DealLineItem) []byte {
	if items == nil {
		items = []models.DealLineItem{}
	}
	b, _ := json.Marshal(items)
	return b
}

// DecodeLineItemsPatch turns a PATCH body's line_items (decoded into
// map[string]any, so []any of maps, or null) into typed inputs.
func DecodeLineItemsPatch(v any) ([]DealLineItemInput, error) {
	switch t := v.(type) {
	case nil:
		return nil, nil
	case []DealLineItemInput:
		return t, nil
	case []any:
		raw, err := json.Marshal(t)
		if err != nil {
			return nil, fmt.Errorf("%w: line_items: %v", ErrInvalidInput, err)
		}
		var out []DealLineItemInput
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, fmt.Errorf("%w: line_items must be an array of {product, description, quantity, unit_price, discount_pct, term_months}", ErrInvalidInput)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("%w: line_items must be an array", ErrInvalidInput)
	}
}

// prepareDealPatch applies the line-item amount rule to a PATCH body:
//   - line_items present: normalised, and when non-empty amount becomes their
//     sum (a client amount in the same body is ignored); [] or null clears the
//     breakdown and leaves amount as sent.
//   - line_items absent but the deal already has some: a client amount is
//     dropped, because amount is the sum of the stored lines.
func (r *Repository) prepareDealPatch(patch map[string]any, before *models.Deal) error {
	if raw, ok := patch["line_items"]; ok {
		in, err := DecodeLineItemsPatch(raw)
		if err != nil {
			return err
		}
		items, sum, err := NormalizeDealLineItems(in, r.NewID)
		if err != nil {
			return err
		}
		patch["line_items"] = items
		if len(items) > 0 {
			patch["amount"] = sum
		}
	} else if before != nil && len(before.LineItems) > 0 {
		delete(patch, "amount")
	}
	if v, ok := patch["forecast_category"].(string); ok && strings.TrimSpace(v) != "" &&
		!models.InVocab(strings.TrimSpace(v), models.ForecastCategories) {
		return fmt.Errorf("%w: %s", ErrInvalidInput, models.VocabError("forecast_category", models.ForecastCategories))
	}
	return nil
}

// patchText is the stored value of a nullable text field from a PATCH body:
// null and blank clear it.
func patchText(v any) any {
	s, ok := v.(string)
	if !ok {
		return nil
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return s
}
