package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ownedTables are the tables whose rows carry a sales-rep owner. RecordOwner
// only reads from these, so the table name never comes from a caller.
var ownedTables = map[string]bool{
	"crm_accounts": true, "crm_contacts": true, "crm_leads": true,
	"crm_deals": true, "crm_quotes": true, "crm_activities": true,
	"crm_tickets": true, "crm_campaigns": true,
	"crm_module_records": true,
}

// RecordOwner returns the owner of one row. found is false when the id is not
// a uuid or no row has it; the caller's own write then reports the 404.
func (r *Repository) RecordOwner(ctx context.Context, table, id string) (owner string, found bool, err error) {
	if !ownedTables[table] {
		return "", false, fmt.Errorf("record owner: table %q is not owned", table)
	}
	parsed, perr := uuid.Parse(id)
	if perr != nil {
		return "", false, nil
	}
	err = r.db(ctx).QueryRow(ctx, `SELECT owner FROM `+table+` WHERE id = $1`, parsed).Scan(&owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return owner, true, nil
}
