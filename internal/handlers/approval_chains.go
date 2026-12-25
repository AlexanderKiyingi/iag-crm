package handlers

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"

	"github.com/alvor-technologies/iag-platform-go/apierr"
	"github.com/alvor-technologies/iag-platform-go/approvalchain"
	"github.com/alvor-technologies/iag-platform-go/approvalchain/chainhttp"
	"github.com/iag/crm/backend/internal/approvals"
	"github.com/iag/crm/backend/internal/auth"
	"github.com/iag/crm/backend/internal/middleware"
	"github.com/iag/crm/backend/internal/models"
)

// Permissions of the stored approval chains (APPROVAL_CHAINS_FROM_DB).
const (
	// PermManageApprovalChains edits CRM's chains: who approves a discounted
	// quote, from what discount, and who approves commissions.
	PermManageApprovalChains = "approval_chains.manage"
	// PermConfirmMoneyApprovalChains confirms a change someone else made to a
	// chain that moves money (the commission chain).
	PermConfirmMoneyApprovalChains = "finance.confirm_money_approval_chains"
)

// MountApprovalChains serves the stored chains: the read routes to any
// signed-in user, the admin routes to PermManageApprovalChains. It does
// nothing while the store is off.
func (h *API) MountApprovalChains(v1 *gin.RouterGroup) {
	if h.Chains == nil {
		return
	}
	hs := &chainhttp.Handlers{
		Store:   h.Chains,
		ActorID: callerEmail,
		MayConfirmMoney: func(c *gin.Context) bool {
			return auth.HasPerm(c, PermConfirmMoneyApprovalChains)
		},
	}
	hs.MountRead(v1.Group("", signedIn()))
	hs.MountAdmin(v1.Group("", auth.RequirePerm(PermManageApprovalChains)))
}

func signedIn() gin.HandlerFunc {
	return func(c *gin.Context) {
		if _, ok := middleware.Claims(c); !ok {
			apierr.Unauthorized(c, "authentication required")
			return
		}
		c.Next()
	}
}

// chainActor is the caller as the engine sees them. The legacy role (resolved
// from groups by models.RoleFromGroups) goes in as a role and the raw groups
// as groups, so a desk can name either. A call with no claims (service to
// service) is not narrowed, as everywhere else in this service.
func chainActor(c *gin.Context) approvalchain.Actor {
	claims, ok := middleware.Claims(c)
	if !ok || claims == nil {
		return approvalchain.Actor{ID: "system", Admin: true}
	}
	roles := []string{"authenticated", models.RoleFromGroups(claims.Groups, claims.IsSuperuser)}
	return approvalchain.Actor{
		ID:      strings.TrimSpace(claims.Email),
		Roles:   roles,
		Groups:  claims.Groups,
		Admin:   claims.IsSuperuser,
		HasPerm: func(code string) bool { return auth.HasPerm(c, code) },
	}
}

// chainDenied answers 403 for a refused approval and reports whether it did.
func chainDenied(c *gin.Context, err error, what string) bool {
	if err == nil {
		return false
	}
	if approvals.IsDenied(err) {
		apierr.Forbidden(c, "you do not hold the desk that "+what)
		return true
	}
	apierr.JSONStatus(c, http.StatusInternalServerError, "approval chain unavailable: "+err.Error())
	return true
}

// discountDesks is the discount chain as it stands now.
func (h *API) discountChain(ctx context.Context) (*approvalchain.Chain, error) {
	eng, err := h.Chains.Engine(ctx)
	if err != nil {
		return nil, err
	}
	pinned, err := h.Chains.Pin(ctx, approvals.ChainQuoteDiscount)
	if err != nil {
		return nil, err
	}
	ch, ok := eng.Registry().Get(pinned)
	if !ok {
		return nil, approvalchain.ErrUnknownChain
	}
	return ch, nil
}

// quoteDiscountNeedsApproval reports whether a discount needs a desk, and the
// discount from which one is needed (for the message).
func (h *API) quoteDiscountNeedsApproval(ctx context.Context, pct float64) (needs bool, from float64, err error) {
	if h.Chains == nil {
		return pct > models.QuoteDiscountApprovalPct, models.QuoteDiscountApprovalPct, nil
	}
	ch, err := h.discountChain(ctx)
	if err != nil {
		return false, 0, err
	}
	engaged := ch.Engaged(approvalchain.Options{Measures: map[string]float64{approvals.MeasureDiscountPct: pct}})
	for _, d := range ch.Desks {
		if d.MinAmount > 0 && (from == 0 || d.MinAmount < from) {
			from = d.MinAmount
		}
	}
	return len(engaged) > 0, from, nil
}

// mayApproveQuote reports whether the caller may approve a quote. aborted
// means it already answered (the price list was unavailable).
//
// Switch off: today's rule, the caller's role. Switch on: the caller holds a
// desk of the discount chain. When an administrator has given the chain more
// than one desk, the discount of this quote decides which desk must act, so
// the price list is read; with one desk it is not (the decision cannot depend
// on it).
func (h *API) mayApproveQuote(c *gin.Context, id string, lines func() ([]models.QuoteLineItem, string)) (ok, aborted bool) {
	if h.Chains == nil {
		return callerMayApproveQuotes(c), false
	}
	ctx := c.Request.Context()
	ch, err := h.discountChain(ctx)
	if err != nil {
		chainDenied(c, err, "approves a discounted quote")
		return false, true
	}
	opt := approvalchain.Options{}
	if len(ch.Desks) > 1 {
		ls, currency := lines()
		list, err := h.quotePriceList(ctx, ls)
		if err != nil {
			priceListFailed(c, err)
			return false, true
		}
		opt.Measures = map[string]float64{approvals.MeasureDiscountPct: models.QuoteMaxDiscountPct(ls, currency, list)}
	}
	_, err = approvals.Decide(ctx, h.Chains, approvals.ChainQuoteDiscount, chainActor(c), opt, "")
	if err == nil {
		return true, false
	}
	if approvals.IsDenied(err) {
		return false, false
	}
	chainDenied(c, err, "approves a discounted quote")
	return false, true
}

// quoteLinesForApproval is the lines and currency an approval is judged on:
// the PATCH's when it carries them, else the stored quote's.
func (h *API) quoteLinesForApproval(c *gin.Context, id string, patch map[string]any) func() ([]models.QuoteLineItem, string) {
	return func() ([]models.QuoteLineItem, string) {
		cur, err := h.Repo.GetQuote(c.Request.Context(), id)
		if err != nil {
			return quoteLinesFrom(patch["line_items"]), ""
		}
		lines, currency := cur.LineItems, cur.Currency
		if raw, ok := patch["line_items"]; ok {
			lines = quoteLinesFrom(raw)
		}
		if v, ok := patch["currency"].(string); ok && strings.TrimSpace(v) != "" {
			currency = v
		}
		return lines, currency
	}
}

// commissionApprovalDenied runs the commission chain for one approval. True
// means it answered 403 (or 500 when the chain cannot be read).
func (h *API) commissionApprovalDenied(c *gin.Context, id string) bool {
	if h.Chains == nil {
		return false
	}
	var opt approvalchain.Options
	owner := ""
	if cm, err := h.Repo.GetCommission(c.Request.Context(), id); err == nil {
		opt.Amount = cm.Amount
		owner = cm.OwnerID
	} else if !errors.Is(err, pgx.ErrNoRows) {
		// A commission that cannot be read is reported by the approval itself.
		return false
	}
	_, err := approvals.Decide(c.Request.Context(), h.Chains, approvals.ChainCommission, chainActor(c), opt, owner)
	return chainDenied(c, err, "approves commissions")
}
