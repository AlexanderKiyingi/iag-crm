package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"

	"github.com/alvor-technologies/iag-platform-go/apierr"
	"github.com/iag/crm/backend/internal/events"
	"github.com/iag/crm/backend/internal/middleware"
	"github.com/iag/crm/backend/internal/models"
	"github.com/iag/crm/backend/internal/store"
)

// Deal workspace: next step, forecast category, lost reason, line items,
// change history, the slippage waterfall and per-user notification
// preferences. See db/migrations/0023_deal_fields_history.sql.

// validateDealCreateWorkspace checks the 0023 fields of a POST /deals body.
func validateDealCreateWorkspace(c *gin.Context, in *store.DealInput) bool {
	if !requireVocab(c, "forecast_category", strings.TrimSpace(in.ForecastCategory), models.ForecastCategories) {
		return false
	}
	if _, _, err := store.NormalizeDealLineItems(in.LineItems, func() string { return "" }); err != nil {
		badRequest(c, strings.TrimPrefix(err.Error(), store.ErrInvalidInput.Error()+": "))
		return false
	}
	return true
}

// validateDealPatchWorkspace checks the 0023 fields of a sparse PATCH body.
// null (and "") clears next_step, next_step_due, forecast_category and
// lost_reason. line_items is decoded here, with string-encoded numbers
// accepted as on create, and replaced in the patch by typed inputs.
func validateDealPatchWorkspace(c *gin.Context, patch map[string]any) bool {
	for _, f := range []string{"next_step", "lost_reason", "forecast_category", "next_step_due"} {
		v, ok := patch[f]
		if !ok || v == nil {
			continue
		}
		if _, isStr := v.(string); !isStr {
			badRequest(c, f+" must be a string or null")
			return false
		}
	}
	if s, ok := patch["forecast_category"].(string); ok &&
		!requireVocab(c, "forecast_category", strings.TrimSpace(s), models.ForecastCategories) {
		return false
	}
	if s, ok := patch["next_step_due"].(string); ok && strings.TrimSpace(s) != "" && !validDate(s) {
		badRequest(c, "next_step_due must be YYYY-MM-DD")
		return false
	}
	if raw, ok := patch["line_items"]; ok && raw != nil {
		b, err := json.Marshal(raw)
		if err != nil {
			badRequest(c, "line_items must be an array")
			return false
		}
		var items []store.DealLineItemInput
		if err := json.Unmarshal(coerceJSONScalars(b, &items), &items); err != nil {
			badRequest(c, "line_items must be an array of {product, description, quantity, unit_price, discount_pct, term_months}")
			return false
		}
		if _, _, err := store.NormalizeDealLineItems(items, func() string { return "" }); err != nil {
			badRequest(c, strings.TrimPrefix(err.Error(), store.ErrInvalidInput.Error()+": "))
			return false
		}
		patch["line_items"] = items
	}
	return true
}

func validDate(s string) bool {
	s = strings.TrimSpace(s)
	for _, layout := range []string{"2006-01-02", time.RFC3339} {
		if _, err := time.Parse(layout, s); err == nil {
			return true
		}
	}
	return false
}

// MarkDealLost is POST /deals/:id/lost {reason}. It goes through
// store.SetDealStage like PATCH /deals/:id/stage, in one transaction with the
// stage history row and the deal.updated event.
func (h *API) MarkDealLost(c *gin.Context) {
	var in struct {
		Reason string `json:"reason"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || strings.TrimSpace(in.Reason) == "" {
		badRequest(c, "reason is required")
		return
	}
	// Main has no write-side rep scoping on deals yet (iag-crm#19 adds
	// ownerMayWrite); this new verb applies the read rule so a sales rep cannot
	// close another rep's deal.
	cur, err := h.Repo.GetDeal(c.Request.Context(), c.Param("id"))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "mark lost failed")
		return
	}
	if !enforceOwner(c, cur.Owner) {
		return
	}
	var item models.Deal
	if err := h.Repo.WithinTx(c.Request.Context(), func(ctx context.Context) error {
		var e error
		item, e = h.Repo.MarkDealLost(ctx, c.Param("id"), in.Reason)
		if e != nil {
			return e
		}
		if h.Events != nil {
			return h.Events.EnqueueCommercial(ctx, events.TypeDealUpdated, map[string]any{
				"deal_id": item.ID, "stage": item.Stage,
			}, item.ID)
		}
		return nil
	}); err != nil {
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			notFound(c)
		case errors.Is(err, store.ErrInvalidInput):
			badRequest(c, "reason is required")
		case errors.Is(err, store.ErrDealARBooked):
			apierr.JSONStatus(c, http.StatusConflict, err.Error())
		default:
			apierr.JSONStatus(c, http.StatusInternalServerError, "mark lost failed")
		}
		return
	}
	h.recordAudit(c, "DealLost", store.AuditDetail("deal", h.auditLabel(c, "deal", item.ID), "lost: "+strings.TrimSpace(in.Reason)))
	c.JSON(http.StatusOK, item)
}

// GetDealHistory is GET /deals/:id/history → {data:[{changed_at, changed_by,
// field, from, to}]}, newest first.
func (h *API) GetDealHistory(c *gin.Context) {
	deal, err := h.Repo.GetDeal(c.Request.Context(), c.Param("id"))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "deal history failed")
		return
	}
	if !enforceOwner(c, deal.Owner) {
		return
	}
	items, err := h.Repo.ListDealHistory(c.Request.Context(), deal.ID)
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "deal history failed")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": items})
}

// GetDealSlippage is GET /deals/slippage?period=YYYY-Qn[&owner=] (UTC
// quarter; default the current one). One row per currency. The exact rules
// are on store.SlippageRow (store/deal_slippage.go) and in
// docs/FRONTEND_INTEGRATION.md: starting, added, pulled_in, slipped_out, won,
// lost and ending, replayed from crm_deal_history; a deal with no history
// before migration 0023 is reconstructed from its current state. A sales rep
// sees only their own deals.
func (h *API) GetDealSlippage(c *gin.Context) {
	period := strings.TrimSpace(c.Query("period"))
	if period == "" {
		period = store.CurrentQuarter(time.Now())
	}
	opts := scopedListOpts(c)
	rep, err := h.Repo.DealSlippage(c.Request.Context(), period, time.Now(), opts.Owner, opts.ScopeOwner)
	if err != nil {
		if errors.Is(err, store.ErrInvalidInput) {
			badRequest(c, "period must be YYYY-Qn")
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "deal slippage failed")
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"data": rep.Rows,
		"meta": gin.H{
			"total":        len(rep.Rows),
			"period":       rep.Period,
			"period_start": rep.PeriodStart,
			"period_end":   rep.PeriodEnd,
			"as_of":        rep.AsOf,
		},
	})
}

// notificationUserKey is the caller's identity for preferences: the
// lower-cased token email (what crm_deals.owner holds), or "sub:<subject>"
// for a token without one.
func notificationUserKey(c *gin.Context) (string, bool) {
	claims, ok := middleware.Claims(c)
	if !ok || claims == nil {
		apierr.Unauthorized(c, "authentication required")
		return "", false
	}
	if e := strings.ToLower(strings.TrimSpace(claims.Email)); e != "" {
		return e, true
	}
	if s := strings.TrimSpace(claims.Subject); s != "" {
		return "sub:" + s, true
	}
	apierr.JSONStatus(c, http.StatusForbidden, "token carries no user identity")
	return "", false
}

// GetNotificationPreferences is GET /notification-preferences: the caller's
// own preferences, defaults (in_app true, email false) filled in.
func (h *API) GetNotificationPreferences(c *gin.Context) {
	key, ok := notificationUserKey(c)
	if !ok {
		return
	}
	p, err := h.Repo.GetNotificationPreferences(c.Request.Context(), key)
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "notification preferences failed")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": p})
}

// PutNotificationPreferences is PUT /notification-preferences: replaces the
// caller's own preferences. Unknown keys, events or channels answer 400; an
// event or channel left out is stored at its default.
func (h *API) PutNotificationPreferences(c *gin.Context) {
	key, ok := notificationUserKey(c)
	if !ok {
		return
	}
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		badRequest(c, "invalid body")
		return
	}
	p, err := store.ParseNotificationPreferences(body)
	if err != nil {
		badRequest(c, strings.TrimPrefix(err.Error(), store.ErrInvalidInput.Error()+": "))
		return
	}
	out, err := h.Repo.PutNotificationPreferences(c.Request.Context(), key, p)
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "save notification preferences failed")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}
