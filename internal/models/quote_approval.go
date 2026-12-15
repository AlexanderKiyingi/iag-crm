package models

import (
	"math"
	"strings"
)

// Quote approval: a quote priced more than QuoteDiscountApprovalPct below the
// price list (the CRM's `products` module records) must be approved by a
// sales manager before it is sent. The CRM app shows the same rule; this is
// where it is enforced.

// QuoteDiscountApprovalPct is the deepest discount off list a rep may send
// without a manager's approval.
const QuoteDiscountApprovalPct = 15.0

// Quote statuses that are plain edits (sent and signed come from actions).
const (
	QuoteStatusDraft    = "draft"
	QuoteStatusInReview = "in_review"
	QuoteStatusApproved = "approved"
	QuoteStatusSent     = "sent"
	QuoteStatusSigned   = "signed"
	QuoteStatusDeclined = "declined"
)

// PriceListEntry is one active product on the price list.
type PriceListEntry struct {
	Name     string
	SKU      string
	Price    float64
	Currency string
}

// listEntryFor finds a line's product: by SKU (the line's lot_ref), else by
// exact name, case-insensitively. A product in another currency than the
// quote is not a match, since the two prices cannot be compared.
func listEntryFor(line QuoteLineItem, currency string, list []PriceListEntry) (PriceListEntry, bool) {
	cur := strings.ToUpper(strings.TrimSpace(currency))
	sameCurrency := func(p PriceListEntry) bool {
		pc := strings.ToUpper(strings.TrimSpace(p.Currency))
		return pc == "" || cur == "" || pc == cur
	}
	if sku := strings.ToLower(strings.TrimSpace(line.LotRef)); sku != "" {
		for _, p := range list {
			if strings.ToLower(strings.TrimSpace(p.SKU)) == sku && sameCurrency(p) {
				return p, true
			}
		}
	}
	if name := strings.ToLower(strings.TrimSpace(line.Description)); name != "" {
		for _, p := range list {
			if strings.ToLower(strings.TrimSpace(p.Name)) == name && sameCurrency(p) {
				return p, true
			}
		}
	}
	return PriceListEntry{}, false
}

// LineCodeOnPriceList reports whether a line names a product code (lot_ref)
// that the list carries, in any currency. A line with no code is free text
// and is never priced from a list by code.
func LineCodeOnPriceList(line QuoteLineItem, list []PriceListEntry) bool {
	sku := strings.ToLower(strings.TrimSpace(line.LotRef))
	if sku == "" {
		return true
	}
	for _, p := range list {
		if strings.ToLower(strings.TrimSpace(p.SKU)) == sku {
			return true
		}
	}
	return false
}

// QuoteMaxDiscountPct is the deepest discount below list price across the
// lines, in percent rounded to one decimal; 0 when no line is under list or
// on the list at all.
func QuoteMaxDiscountPct(lines []QuoteLineItem, currency string, list []PriceListEntry) float64 {
	max := 0.0
	for _, l := range lines {
		p, ok := listEntryFor(l, currency, list)
		if !ok || p.Price <= 0 || l.Price >= p.Price {
			continue
		}
		pct := math.Round((p.Price-l.Price)/p.Price*1000) / 10
		if pct > max {
			max = pct
		}
	}
	return max
}

// QuoteNeedsApproval reports whether a quote's lines go past the discount limit.
func QuoteNeedsApproval(lines []QuoteLineItem, currency string, list []PriceListEntry) bool {
	return QuoteMaxDiscountPct(lines, currency, list) > QuoteDiscountApprovalPct
}

// IsQuoteApprover reports whether a role may approve a discounted quote:
// the managing director (CRM administrators, superusers) and the head of
// commercial (CRM sales managers).
func IsQuoteApprover(role string) bool {
	return role == "md" || role == "head_commercial"
}
