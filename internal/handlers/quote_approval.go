package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"

	"github.com/alvor-technologies/iag-platform-go/apierr"
	"github.com/iag/crm/backend/internal/middleware"
	"github.com/iag/crm/backend/internal/models"
)

// callerMayApproveQuotes reports whether the caller is a sales manager or
// above. A call with no claims (service to service) is not narrowed, the
// same rule viewerScope applies.
func callerMayApproveQuotes(c *gin.Context) bool {
	claims, ok := middleware.Claims(c)
	if !ok || claims == nil {
		return true
	}
	return models.IsQuoteApprover(models.RoleFromGroups(claims.Groups, claims.IsSuperuser))
}

// quoteLinesFrom reads `line_items` out of a sparse PATCH body.
func quoteLinesFrom(raw any) []models.QuoteLineItem {
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var lines []models.QuoteLineItem
	_ = json.Unmarshal(b, &lines)
	return lines
}

// guardQuoteApproval enforces the discount approval rule on a quote PATCH,
// and may rewrite the patch. False means it aborted.
//
//   - Only a sales manager or administrator may set status `approved` (403).
//   - Anyone else who re-prices an approved quote past the discount limit
//     sends it back to `in_review`: the approval was for the old prices.
func (h *API) guardQuoteApproval(c *gin.Context, id string, patch map[string]any) bool {
	// Whether the caller may approve is worked out only when the PATCH needs
	// it (an approval, or new lines): with stored chains it may read prices.
	known, may := false, false
	mayApprove := func() (ok, aborted bool) {
		if !known {
			var aborted bool
			may, aborted = h.mayApproveQuote(c, id, h.quoteLinesForApproval(c, id, patch))
			if aborted {
				return false, true
			}
			known = true
		}
		return may, false
	}
	status, setsStatus := patch["status"].(string)
	status = strings.ToLower(strings.TrimSpace(status))
	if setsStatus && status == models.QuoteStatusApproved {
		approver, aborted := mayApprove()
		if aborted {
			return false
		}
		if !approver {
			cur, err := h.Repo.GetQuote(c.Request.Context(), id)
			if err == nil && strings.EqualFold(cur.Status, models.QuoteStatusApproved) {
				// An edit form re-sends the status it was given; that is not an approval.
			} else {
				apierr.JSONStatus(c, http.StatusForbidden, "only a sales manager or administrator can approve a quote")
				return false
			}
		}
	}
	rawLines, linesChanged := patch["line_items"]
	if !linesChanged {
		return true
	}
	approver, aborted := mayApprove()
	if aborted {
		return false
	}
	if approver {
		return true
	}
	cur, err := h.Repo.GetQuote(c.Request.Context(), id)
	if err != nil {
		// The PATCH itself reports a missing quote.
		return true
	}
	next := strings.ToLower(cur.Status)
	if setsStatus {
		next = status
	}
	if next != models.QuoteStatusApproved {
		return true
	}
	currency := cur.Currency
	if v, ok := patch["currency"].(string); ok && strings.TrimSpace(v) != "" {
		currency = v
	}
	lines := quoteLinesFrom(rawLines)
	list, err := h.quotePriceList(c.Request.Context(), lines)
	if err != nil {
		priceListFailed(c, err)
		return false
	}
	needs, _, err := h.quoteDiscountNeedsApproval(c.Request.Context(), models.QuoteMaxDiscountPct(lines, currency, list))
	if err != nil {
		chainDenied(c, err, "approves a discounted quote")
		return false
	}
	if needs {
		patch["status"] = models.QuoteStatusInReview
	}
	return true
}

// quoteSendBlocked answers 409 when a quote past the discount limit has not
// been approved. True means it answered.
func (h *API) quoteSendBlocked(c *gin.Context, id string) bool {
	cur, err := h.Repo.GetQuote(c.Request.Context(), id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return true
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "get quote failed")
		return true
	}
	if strings.EqualFold(cur.Status, models.QuoteStatusApproved) {
		return false
	}
	list, err := h.quotePriceList(c.Request.Context(), cur.LineItems)
	if err != nil {
		priceListFailed(c, err)
		return true
	}
	pct := models.QuoteMaxDiscountPct(cur.LineItems, cur.Currency, list)
	needs, from, err := h.quoteDiscountNeedsApproval(c.Request.Context(), pct)
	if err != nil {
		chainDenied(c, err, "approves a discounted quote")
		return true
	}
	if needs {
		if h.Chains != nil {
			apierr.JSONStatus(c, http.StatusConflict, fmt.Sprintf(
				"this quote is %.1f%% under list price (a sales manager must approve discounts of %.1f%% or more); a sales manager must approve it before it is sent",
				pct, from))
			return true
		}
		apierr.JSONStatus(c, http.StatusConflict, fmt.Sprintf(
			"this quote is %.1f%% under list price (limit %.0f%%); a sales manager must approve it before it is sent",
			pct, from))
		return true
	}
	return false
}

// errFinancePricesUnavailable: a quote line names a product only finance's
// list carries, and finance could not be reached, so its discount cannot be
// checked. Refusing beats letting an unchecked discount through.
var errFinancePricesUnavailable = errors.New("finance price list unavailable")

// quotePriceList is the list the discount rule prices quote lines against:
// finance's stock items first (finance owns products), then the CRM's own
// products for anything finance does not carry. When finance cannot be
// reached, lines priced from the CRM's own list are still checked; only a
// line whose code the CRM's list lacks is refused.
func (h *API) quotePriceList(ctx context.Context, lines []models.QuoteLineItem) ([]models.PriceListEntry, error) {
	local, err := h.Repo.QuotePriceList(ctx)
	if err != nil {
		return nil, err
	}
	if h.Finance == nil || !h.Finance.Enabled() {
		return local, nil
	}
	products, err := h.Finance.ListProducts(ctx, h.financeCurrency())
	if err != nil {
		for _, l := range lines {
			if !models.LineCodeOnPriceList(l, local) {
				slog.Warn("quote price list: finance unreachable for a finance-priced line", "code", l.LotRef, "err", err)
				return nil, errFinancePricesUnavailable
			}
		}
		return local, nil
	}
	list := make([]models.PriceListEntry, 0, len(products)+len(local))
	for _, p := range products {
		if p.Active {
			list = append(list, models.PriceListEntry{Name: p.Name, SKU: p.Code, Price: p.Price, Currency: p.Currency})
		}
	}
	return append(list, local...), nil
}

func priceListFailed(c *gin.Context, err error) {
	if errors.Is(err, errFinancePricesUnavailable) {
		apierr.JSONStatus(c, http.StatusServiceUnavailable, "finance's price list can't be reached, so this quote's discount can't be checked; try again shortly")
		return
	}
	apierr.JSONStatus(c, http.StatusInternalServerError, "price list unavailable")
}
