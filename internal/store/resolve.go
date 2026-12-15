package store

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
)

// resolveTables maps a record kind to its table and the column holding the
// number people see (and links carry) instead of the uuid.
// alt, when set, is a second number column: accounts link by their party code
// (CUS-0012) and, without one, by their link number (ACCT-0003).
var resolveTables = map[string]struct{ table, column, owner, alt string }{
	"account":  {"crm_accounts", "code", "owner", "ref"},
	"contact":  {"crm_contacts", "code", "owner", ""},
	"lead":     {"crm_leads", "code", "owner", ""},
	"deal":     {"crm_deals", "code", "owner", ""},
	"activity": {"crm_activities", "code", "owner", ""},
	"quote":    {"crm_quotes", "ref", "owner", ""},
	"case":     {"crm_tickets", "ref", "owner", ""},
	// Sequences have no owner; journeys.read is the whole check.
	"sequence": {"crm_journeys", "code", "''", ""},
}

// ErrUnknownKind is a resolve request for a kind with no record numbers.
var ErrUnknownKind = errors.New("unknown record kind")

// ResolveRecord finds a record by its number (CUS-0012, DEAL-0003, QT-0001,
// CASE-0007), ignoring case. It returns the id and the owner, so the caller
// can apply the same per-rep check as opening the record; pgx.ErrNoRows when
// no record carries the number.
func (r *Repository) ResolveRecord(ctx context.Context, kind, number string) (id, owner string, err error) {
	t, ok := resolveTables[kind]
	if !ok {
		return "", "", ErrUnknownKind
	}
	number = strings.TrimSpace(number)
	if number == "" {
		return "", "", pgx.ErrNoRows
	}
	// Table and columns come from the fixed map above, never from the request.
	match := `upper(` + t.column + `) = upper($1)`
	where, order := match, ""
	if t.alt != "" {
		// The party code wins over a link number that happens to read the same.
		where = `(` + match + ` OR upper(` + t.alt + `) = upper($1))`
		order = ` ORDER BY COALESCE(` + match + `, false) DESC`
	}
	err = r.db(ctx).QueryRow(ctx,
		`SELECT id::text, COALESCE(`+t.owner+`, '') FROM `+t.table+` WHERE `+where+order+` LIMIT 1`,
		number).Scan(&id, &owner)
	return id, owner, err
}
