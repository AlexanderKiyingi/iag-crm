package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// quoteRefAttempts bounds the retries when two quotes are created at once and
// both mint the same number: crm_quotes.ref is UNIQUE, so the loser retries
// with the next one.
const quoteRefAttempts = 10

// nextQuoteRef mints the next QT-#### quote number across every quote (not
// only the caller's), so reps never collide on a number they cannot see.
func (r *Repository) nextQuoteRef(ctx context.Context) (string, error) {
	var max int
	err := r.db(ctx).QueryRow(ctx, `
		SELECT COALESCE(MAX(
			NULLIF(regexp_replace(ref, '[^0-9]', '', 'g'), '')::int
		), 0)
		FROM crm_quotes
		WHERE ref ~* '^QT-[0-9]+$'
	`).Scan(&max)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("QT-%04d", max+1), nil
}

// nextCaseRef mints the next CASE-#### number across every case.
func (r *Repository) nextCaseRef(ctx context.Context) (string, error) {
	var max int
	err := r.db(ctx).QueryRow(ctx, `
		SELECT COALESCE(MAX(
			NULLIF(regexp_replace(ref, '[^0-9]', '', 'g'), '')::int
		), 0)
		FROM crm_tickets
		WHERE ref ~* '^CASE-[0-9]+$'
	`).Scan(&max)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("CASE-%04d", max+1), nil
}

// isRefClash reports a unique violation on a quote or case number.
func isRefClash(err error) bool { return isQuoteRefClash(err) }

// isQuoteRefClash reports a unique violation on the quote number.
func isQuoteRefClash(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && strings.Contains(pgErr.ConstraintName, "ref")
}
