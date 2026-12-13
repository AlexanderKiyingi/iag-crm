package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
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
	approver := callerMayApproveQuotes(c)
	status, setsStatus := patch["status"].(string)
	status = strings.ToLower(strings.TrimSpace(status))
	if setsStatus && status == models.QuoteStatusApproved && !approver {
		cur, err := h.Repo.GetQuote(c.Request.Context(), id)
		if err == nil && strings.EqualFold(cur.Status, models.QuoteStatusApproved) {
			// An edit form re-sends the status it was given; that is not an approval.
		} else {
			apierr.JSONStatus(c, http.StatusForbidden, "only a sales manager or administrator can approve a quote")
			return false
		}
	}
	rawLines, linesChanged := patch["line_items"]
	if !linesChanged || approver {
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
	list, err := h.Repo.QuotePriceList(c.Request.Context())
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "price list unavailable")
		return false
	}
	if models.QuoteNeedsApproval(quoteLinesFrom(rawLines), currency, list) {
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
	list, err := h.Repo.QuotePriceList(c.Request.Context())
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "price list unavailable")
		return true
	}
	if pct := models.QuoteMaxDiscountPct(cur.LineItems, cur.Currency, list); pct > models.QuoteDiscountApprovalPct {
		apierr.JSONStatus(c, http.StatusConflict, fmt.Sprintf(
			"this quote is %.1f%% under list price (limit %.0f%%); a sales manager must approve it before it is sent",
			pct, models.QuoteDiscountApprovalPct))
		return true
	}
	return false
}
