package store

import (
	"context"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/iag/crm/backend/internal/models"
)

// QuotePriceList reads the active products off the price list (`products`
// module records), for the quote discount check. Every product, not the
// caller's scope: the price list is shared.
func (r *Repository) QuotePriceList(ctx context.Context) ([]models.PriceListEntry, error) {
	rows, err := r.db(ctx).Query(ctx, `
		SELECT name,
		       COALESCE(field_values->>'sku', ''),
		       COALESCE(field_values->>'price', ''),
		       COALESCE(field_values->>'currency', '')
		FROM crm_module_records
		WHERE module = 'products' AND COALESCE(status, '') <> 'inactive'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.PriceListEntry
	for rows.Next() {
		var p models.PriceListEntry
		var price string
		if err := rows.Scan(&p.Name, &p.SKU, &price, &p.Currency); err != nil {
			return nil, err
		}
		p.Price, _ = strconv.ParseFloat(strings.TrimSpace(price), 64)
		out = append(out, p)
	}
	return out, rows.Err()
}

// SetQuoteStatus moves a quote to a status directly. It is for the Send and
// Sign actions only: PatchQuote refuses `sent` and `signed` so an edit cannot
// skip those actions, and the actions themselves went through PatchQuote, so
// both answered 500 for every quote not already in that status.
func (r *Repository) SetQuoteStatus(ctx context.Context, id, status string) (models.Quote, error) {
	tag, err := r.db(ctx).Exec(ctx, `UPDATE crm_quotes SET status = $2, updated_at = NOW() WHERE id = $1`, id, status)
	if err != nil {
		return models.Quote{}, err
	}
	if tag.RowsAffected() == 0 {
		return models.Quote{}, pgx.ErrNoRows
	}
	return r.GetQuote(ctx, id)
}
