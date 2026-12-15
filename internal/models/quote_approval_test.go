package models

import "testing"

func TestQuoteDiscount(t *testing.T) {
	list := []PriceListEntry{
		{Name: "Robusta FAQ", SKU: "ROB-FAQ", Price: 10000, Currency: "UGX"},
		{Name: "Arabica AA", SKU: "ARA-AA", Price: 20, Currency: "USD"},
	}
	cases := []struct {
		name     string
		lines    []QuoteLineItem
		currency string
		pct      float64
		needs    bool
	}{
		{"at list", []QuoteLineItem{{LotRef: "ROB-FAQ", Price: 10000}}, "UGX", 0, false},
		{"above list", []QuoteLineItem{{LotRef: "ROB-FAQ", Price: 12000}}, "UGX", 0, false},
		{"exactly the limit", []QuoteLineItem{{LotRef: "rob-faq", Price: 8500}}, "UGX", 15, false},
		{"past the limit", []QuoteLineItem{{LotRef: "ROB-FAQ", Price: 8400}}, "UGX", 16, true},
		{"by name", []QuoteLineItem{{Description: "robusta faq", Price: 5000}}, "UGX", 50, true},
		{"not on the list", []QuoteLineItem{{Description: "Freight", Price: 1}}, "UGX", 0, false},
		{"other currency is no match", []QuoteLineItem{{LotRef: "ARA-AA", Price: 1}}, "UGX", 0, false},
		{"deepest line wins", []QuoteLineItem{{LotRef: "ROB-FAQ", Price: 9000}, {LotRef: "ARA-AA", Price: 10}}, "USD", 50, true},
	}
	for _, tc := range cases {
		if got := QuoteMaxDiscountPct(tc.lines, tc.currency, list); got != tc.pct {
			t.Errorf("%s: pct = %v, want %v", tc.name, got, tc.pct)
		}
		if got := QuoteNeedsApproval(tc.lines, tc.currency, list); got != tc.needs {
			t.Errorf("%s: needs = %v, want %v", tc.name, got, tc.needs)
		}
	}
	if QuoteNeedsApproval([]QuoteLineItem{{LotRef: "ROB-FAQ", Price: 1}}, "UGX", nil) {
		t.Error("an empty price list can never require approval")
	}
}

func TestQuoteApprovers(t *testing.T) {
	for role, want := range map[string]bool{"md": true, "head_commercial": true, "head_marketing": false, "sales_rep": false, "support": false, "viewer": false} {
		if IsQuoteApprover(role) != want {
			t.Errorf("%s: approver = %v, want %v", role, !want, want)
		}
	}
}
