package store

import (
	"context"
	"strings"
)

// LegacyCreditLimit is an account whose old CRM-typed credit limit is still on
// record. The column is read-only history now; Finance holds the real limit.
type LegacyCreditLimit struct {
	AccountID          string
	Code               string
	Name               string
	Currency           string
	Amount             string // decimal text, as stored
	FinanceCustomerRef string
}

// ListLegacyCreditLimits returns every account with a non-zero old credit
// limit, ordered by code so batches are stable between runs.
func (r *Repository) ListLegacyCreditLimits(ctx context.Context) ([]LegacyCreditLimit, error) {
	rows, err := r.db(ctx).Query(ctx, `
		SELECT id::text, COALESCE(btrim(code), ''), name, COALESCE(btrim(value_currency), ''),
		       credit_limit::text, COALESCE(upper(btrim(finance_customer_ref)), '')
		  FROM crm_accounts
		 WHERE credit_limit IS NOT NULL AND credit_limit <> 0
		 ORDER BY code NULLS LAST, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LegacyCreditLimit{}
	for rows.Next() {
		var l LegacyCreditLimit
		if err := rows.Scan(&l.AccountID, &l.Code, &l.Name, &l.Currency, &l.Amount, &l.FinanceCustomerRef); err != nil {
			return nil, err
		}
		l.Amount = strings.TrimRight(strings.TrimRight(l.Amount, "0"), ".")
		out = append(out, l)
	}
	return out, rows.Err()
}
