package store

import (
	"fmt"
	"strings"
)

// ReferencedError is a delete refused because other records still point at
// the row. It matches ErrConflict, so a handler that only knows ErrConflict
// still answers 409. Counts holds the blocking references by kind, plural
// ("contacts", "quotes", "tickets"), and only the kinds that are non-zero.
type ReferencedError struct {
	Message string
	Counts  map[string]int
}

func (e *ReferencedError) Error() string        { return e.Message }
func (e *ReferencedError) Is(target error) bool { return target == ErrConflict }

// LeadConvertedError is a second conversion of a lead that already has its
// deal. DealID is that deal, when the lead still records it.
type LeadConvertedError struct {
	DealID string
}

func (e *LeadConvertedError) Error() string        { return "lead already converted" }
func (e *LeadConvertedError) Is(target error) bool { return target == ErrConflict }

// accountReferencedError words the refusal for an account that still has
// contacts, quotes or tickets: migration 0017 made those three account_id
// columns NOT NULL with ON DELETE RESTRICT, so the delete cannot go through
// until they are moved or removed.
func accountReferencedError(contacts, quotes, tickets int) *ReferencedError {
	counts := map[string]int{}
	var parts []string
	for _, k := range []struct {
		n              int
		one, many, key string
	}{
		{contacts, "contact", "contacts", "contacts"},
		{quotes, "quote", "quotes", "quotes"},
		{tickets, "ticket", "tickets", "tickets"},
	} {
		if k.n <= 0 {
			continue
		}
		counts[k.key] = k.n
		word := k.many
		if k.n == 1 {
			word = k.one
		}
		parts = append(parts, fmt.Sprintf("%d %s", k.n, word))
	}
	return &ReferencedError{
		Message: "This customer still has " + joinAnd(parts) + "; move or delete them first",
		Counts:  counts,
	}
}

// joinAnd renders ["a"], ["a","b"], ["a","b","c"] as "a", "a and b",
// "a, b and c".
func joinAnd(parts []string) string {
	switch len(parts) {
	case 0:
		return ""
	case 1:
		return parts[0]
	}
	return strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
}
