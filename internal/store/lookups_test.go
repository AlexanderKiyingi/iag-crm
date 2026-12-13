package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func TestBuildLookupSQL_NoQueryKeepsDefaultLimitAndNoFilter(t *testing.T) {
	sql, args := buildLookupSQL(lookupSpecs["accounts"], LookupOpts{})
	if strings.Contains(sql, "ILIKE") {
		t.Fatalf("no q must not filter: %s", sql)
	}
	if len(args) != 1 || args[0] != 200 {
		t.Fatalf("default limit = %v, want [200]", args)
	}
	if !strings.HasSuffix(sql, "ORDER BY name LIMIT $1") {
		t.Fatalf("order changed without q: %s", sql)
	}
}

func TestBuildLookupSQL_QueryFiltersEverySearchColumnAndRanksPrefix(t *testing.T) {
	sql, args := buildLookupSQL(lookupSpecs["accounts"], LookupOpts{Q: "  ac  ", Limit: 25})
	for _, col := range []string{"name", "code", "email"} {
		if !strings.Contains(sql, "COALESCE("+col+", '') ILIKE $1") {
			t.Errorf("q does not search %s: %s", col, sql)
		}
	}
	if len(args) != 3 || args[0] != "%ac%" || args[1] != "ac%" || args[2] != 25 {
		t.Fatalf("args = %#v", args)
	}
	if !strings.Contains(sql, "ORDER BY CASE WHEN COALESCE(name, '') ILIKE $2 THEN 0 ELSE 1 END, name LIMIT $3") {
		t.Fatalf("prefix ranking missing: %s", sql)
	}
}

func TestBuildLookupSQL_LimitIsClamped(t *testing.T) {
	_, args := buildLookupSQL(lookupSpecs["segments"], LookupOpts{Limit: 5000})
	if args[len(args)-1] != MaxLookupLimit {
		t.Fatalf("limit not clamped: %v", args)
	}
	_, args = buildLookupSQL(lookupSpecs["incoterms"], LookupOpts{})
	if args[len(args)-1] != 50 {
		t.Fatalf("incoterms default limit changed: %v", args)
	}
}

func TestBuildLookupSQL_DistinctKindsKeepDistinctOnFirstInOrder(t *testing.T) {
	sql, args := buildLookupSQL(lookupSpecs["lead_sources"], LookupOpts{Q: "web"})
	if !strings.HasPrefix(sql, "SELECT DISTINCT ON (LOWER(TRIM(source))) ") {
		t.Fatalf("distinct lost: %s", sql)
	}
	if !strings.Contains(sql, "ORDER BY LOWER(TRIM(source)), updated_at DESC LIMIT $2") {
		t.Fatalf("DISTINCT ON needs its expression first in ORDER BY: %s", sql)
	}
	if len(args) != 2 {
		t.Fatalf("args = %#v", args)
	}
}

func TestEscapeLike(t *testing.T) {
	if got := escapeLike(`50%_a\b`); got != `50\%\_a\\b` {
		t.Fatalf("escapeLike = %q", got)
	}
}

func TestLookups_UnknownKind(t *testing.T) {
	r := &Repository{}
	if _, err := r.Lookups(context.Background(), "nope", LookupOpts{}); err == nil ||
		!strings.Contains(err.Error(), "unknown lookup kind") {
		t.Fatalf("err = %v", err)
	}
}

// Every spec selects four columns and searches at least its label, so a new
// kind cannot quietly ship without search.
func TestLookupSpecsAreComplete(t *testing.T) {
	for kind, spec := range lookupSpecs {
		if len(spec.search) == 0 || spec.limit <= 0 || spec.from == "" || spec.order == "" {
			t.Errorf("%s: incomplete spec %+v", kind, spec)
		}
		// Four top-level columns: count commas outside parentheses.
		depth, cols := 0, 1
		for _, ch := range spec.cols {
			switch ch {
			case '(':
				depth++
			case ')':
				depth--
			case ',':
				if depth == 0 {
					cols++
				}
			}
		}
		if cols != 4 {
			t.Errorf("%s: selects %d columns, want 4 (%s)", kind, cols, fmt.Sprint(spec.cols))
		}
	}
}
