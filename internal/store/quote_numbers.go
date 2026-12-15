package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/iag/crm/backend/internal/outbox"
)

// Business numbers (PREFIX-0001) for quotes, deals, leads and tickets.
//
// Each numbered table has a UNIQUE ref column. The next number is max+1 over
// every row of that prefix (not only the caller's), so reps never collide on a
// number they cannot see. Two creates racing for the same number both try to
// insert it; the loser hits the unique index and retries with the next one.

// Ref series: the table that holds the numbers and the prefix they carry.
// Both are constants, never request input, so they are safe to splice into SQL.
type refSeries struct {
	table  string
	prefix string
}

var (
	quoteRefs  = refSeries{table: "crm_quotes", prefix: "QT"}
	dealRefs   = refSeries{table: "crm_deals", prefix: "DL"}
	leadRefs   = refSeries{table: "crm_leads", prefix: "LD"}
	ticketRefs = refSeries{table: "crm_tickets", prefix: "TK"}
)

// refAttempts bounds the retries when two records are created at once and
// both mint the same number.
const refAttempts = 10

// formatRef renders a sequence number as PREFIX-0001 (wider past 9999).
func formatRef(prefix string, n int) string {
	return fmt.Sprintf("%s-%04d", prefix, n)
}

// nextRef mints the next number in a series.
func (r *Repository) nextRef(ctx context.Context, s refSeries) (string, error) {
	var max int
	err := r.db(ctx).QueryRow(ctx, `
		SELECT COALESCE(MAX(
			NULLIF(regexp_replace(ref, '[^0-9]', '', 'g'), '')::int
		), 0)
		FROM `+s.table+`
		WHERE ref ~* $1
	`, "^"+s.prefix+"-[0-9]+$").Scan(&max)
	if err != nil {
		return "", err
	}
	return formatRef(s.prefix, max+1), nil
}

// insertWithRef mints a number and runs insert with it, retrying with the
// next number when the insert clashes on the ref unique index. When ctx
// carries a transaction, each attempt runs under a savepoint, so a clash
// rolls back only that attempt and not the caller's whole transaction.
func (r *Repository) insertWithRef(ctx context.Context, s refSeries, insert func(ref string) error) (string, error) {
	_, inTx := outbox.TxFrom(ctx)
	for attempt := 1; ; attempt++ {
		ref, err := r.nextRef(ctx, s)
		if err != nil {
			return "", err
		}
		if inTx {
			if _, err := r.db(ctx).Exec(ctx, "SAVEPOINT crm_mint_ref"); err != nil {
				return "", err
			}
		}
		err = insert(ref)
		if err == nil {
			if inTx {
				if _, err := r.db(ctx).Exec(ctx, "RELEASE SAVEPOINT crm_mint_ref"); err != nil {
					return "", err
				}
			}
			return ref, nil
		}
		if inTx {
			if _, rbErr := r.db(ctx).Exec(ctx, "ROLLBACK TO SAVEPOINT crm_mint_ref"); rbErr != nil {
				return "", errors.Join(err, rbErr)
			}
		}
		if !isRefClash(err) || attempt >= refAttempts {
			return "", err
		}
	}
}

// isRefClash reports a unique violation on a ref column (crm_quotes'
// inline UNIQUE, or the crm_<table>_ref_key indexes from 0027).
func isRefClash(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && strings.Contains(pgErr.ConstraintName, "ref")
}
