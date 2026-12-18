package store

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// clearAccounts empties crm_accounts for tests that need a known set of
// customers. Contacts, quotes and tickets refuse an account delete
// (ON DELETE RESTRICT, 0017), so rows earlier tests left in them go first;
// every other reference is SET NULL.
func clearAccounts(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	for _, table := range []string{"crm_tickets", "crm_quotes", "crm_contacts", "crm_accounts"} {
		if _, err := pool.Exec(context.Background(), `DELETE FROM `+table); err != nil {
			t.Fatalf("clean %s: %v", table, err)
		}
	}
}
