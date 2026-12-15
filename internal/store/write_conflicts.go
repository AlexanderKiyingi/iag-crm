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
	DealID   string
	DealCode string
}

func (e *LeadConvertedError) Error() string        { return "lead already converted" }
func (e *LeadConvertedError) Is(target error) bool { return target == ErrConflict }

// accountRefs counts what still points at an account. Contacts, quotes and
// tickets hold account_id NOT NULL ON DELETE RESTRICT (migration 0017) and
// can be moved to another customer. Deals and outlets are trading history:
// their foreign keys are ON DELETE SET NULL, so a delete would silently strip
// the customer from them. DMSLinked is a distribution outlet that points back
// at this account (crm_accounts.dms_ref); DMS keeps the account id in
// dms_outlets.crm_ref and is not told about a delete.
type accountRefs struct {
	Contacts, Quotes, Tickets, Deals, Outlets int
	DMSLinked                                 bool
}

// history reports whether the account has anything the platform rule says
// must be kept: once a customer has traded, it is set inactive, not deleted.
func (a accountRefs) history() bool { return a.Deals > 0 || a.Outlets > 0 || a.DMSLinked }

func (a accountRefs) any() bool {
	return a.Contacts+a.Quotes+a.Tickets > 0 || a.history()
}

// accountReferencedError words the refusal. With only contacts, quotes or
// tickets left the answer is to move or delete them; once the customer has
// deals, outlets or a distribution link the answer is to set it inactive.
func accountReferencedError(a accountRefs) *ReferencedError {
	counts := map[string]int{}
	var parts []string
	for _, k := range []struct {
		n              int
		one, many, key string
	}{
		{a.Contacts, "contact", "contacts", "contacts"},
		{a.Quotes, "quote", "quotes", "quotes"},
		{a.Tickets, "ticket", "tickets", "tickets"},
		{a.Deals, "deal", "deals", "deals"},
		{a.Outlets, "outlet", "outlets", "outlets"},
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
	if !a.history() {
		return &ReferencedError{
			Message: "This customer still has " + joinAnd(parts) + "; move or delete them first",
			Counts:  counts,
		}
	}
	var what string
	switch {
	case len(parts) > 0 && a.DMSLinked:
		what = "has " + joinAnd(parts) + " and is linked to a distribution outlet"
	case a.DMSLinked:
		what = "is linked to a distribution outlet"
	default:
		what = "has " + joinAnd(parts)
	}
	if a.DMSLinked {
		counts["distribution_links"] = 1
	}
	return &ReferencedError{
		Message: "This customer " + what + "; set its status to inactive instead of deleting it",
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
