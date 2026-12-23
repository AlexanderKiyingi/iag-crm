package approvals

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/alvor-technologies/iag-platform-go/approvalchain"
	"github.com/alvor-technologies/iag-platform-go/approvalchain/chainstore"
)

// ServiceName is what CRM's chains are stored under.
const ServiceName = "crm"

// Chain keys.
const (
	// ChainQuoteDiscount decides who may approve a quote priced below list.
	ChainQuoteDiscount = "quote.discount"
	// ChainCommission decides who may approve an accrued commission for payout.
	ChainCommission = "commission"
)

// MeasureDiscountPct is the quote's deepest discount below list, in percent
// rounded to one decimal (models.QuoteMaxDiscountPct).
const MeasureDiscountPct = "discount_pct"

// PermCommissionsManage is the permission the commission approval holds today.
const PermCommissionsManage = "commissions.manage"

// QuoteDiscountFrom is where the seeded discount desk engages. Discounts are
// measured to one decimal and today's rule is "more than 15%", so the first
// discount that needs a manager is 15.1; seeding 15.0 would newly stop a quote
// at exactly 15%. An administrator editing the desk sees and sets the value
// in the same one-decimal terms.
const QuoteDiscountFrom = 15.1

// Defaults are the chains as the code behaved before they were stored, so
// switching the store on changes nothing until someone edits a chain.
func Defaults() []chainstore.Default {
	return []chainstore.Default{
		{
			Chain: approvalchain.Chain{
				Key:   ChainQuoteDiscount,
				Label: "Sales manager → Approved",
				Desks: []approvalchain.Desk{{
					Key:   "sales_manager",
					Label: "Sales manager",
					// Today's holders: the roles models.IsQuoteApprover accepts,
					// reached through models.RoleFromGroups. The caller's
					// resolved role is passed as a role too, so the legacy
					// first-match rule still decides.
					Groups:         []string{"crm-administrator", "crm-sales-manager", "md", "head_commercial"},
					Measure:        MeasureDiscountPct,
					MinAmount:      QuoteDiscountFrom,
					AllowRequester: true,
					ActionLabel:    "Approve quote",
					StatusLabel:    "Approved",
				}},
				TerminalLabel: "Approved",
				// A quote under every band needs no approval.
				AllowAutoApprove: true,
			},
			MovesMoney: false,
			Measures:   []string{MeasureDiscountPct},
		},
		{
			Chain: approvalchain.Chain{
				Key:   ChainCommission,
				Label: "Commission approver → Approved",
				Desks: []approvalchain.Desk{{
					Key:   "commissions",
					Label: "Commission approver",
					// Anyone who reaches the route holds the desk; the gate is
					// the permission, as it is today.
					RolePatterns:   []string{".+"},
					RequiredPerm:   PermCommissionsManage,
					AllowRequester: true,
					ActionLabel:    "Approve commission",
					StatusLabel:    "Approved",
				}},
				TerminalLabel: "Approved",
			},
			// An approved commission is paid out: pay.
			MovesMoney: true,
		},
	}
}

// NewStore creates CRM's chain store, its tables, and seeds the defaults.
func NewStore(ctx context.Context, pool *pgxpool.Pool) (*chainstore.Store, error) {
	st, err := chainstore.New(pool, ServiceName, Defaults())
	if err != nil {
		return nil, err
	}
	if err := st.EnsureSchema(ctx); err != nil {
		return nil, fmt.Errorf("approval chains schema: %w", err)
	}
	if err := st.Seed(ctx); err != nil {
		return nil, fmt.Errorf("approval chains seed: %w", err)
	}
	return st, nil
}
