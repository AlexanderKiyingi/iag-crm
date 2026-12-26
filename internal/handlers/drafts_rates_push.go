package handlers

import (
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"

	"github.com/alvor-technologies/iag-platform-go/apierr"
	"github.com/iag/crm/backend/internal/fx"
	"github.com/iag/crm/backend/internal/middleware"
	"github.com/iag/crm/backend/internal/models"
	"github.com/iag/crm/backend/internal/platformauth"
	"github.com/iag/crm/backend/internal/push"
	"github.com/iag/crm/backend/internal/store"
)

// requirePerson returns the signed-in person's claims, or answers 403.
// Drafts and alerts belong to a person; another service has neither.
func requirePerson(c *gin.Context) (*platformauth.Claims, bool) {
	claims, ok := middleware.Claims(c)
	if !ok || claims == nil || claims.IsService() || claims.Subject == "" {
		apierr.JSONStatus(c, http.StatusForbidden, "a signed-in person is required")
		return nil, false
	}
	return claims, true
}

// ListDrafts answers GET /v1/drafts?module=&entity=: the caller's own.
func (h *API) ListDrafts(c *gin.Context) {
	who, ok := requirePerson(c)
	if !ok {
		return
	}
	module, entity := strings.TrimSpace(c.Query("module")), strings.TrimSpace(c.Query("entity"))
	if module == "" || entity == "" {
		badRequest(c, "module and entity are required")
		return
	}
	items, err := h.Repo.ListFormDrafts(c.Request.Context(), who.Subject, module, entity)
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "list drafts failed")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": items})
}

// SaveDraft answers PUT /v1/drafts: a new draft without an id, or a change to
// one of the caller's own.
func (h *API) SaveDraft(c *gin.Context) {
	who, ok := requirePerson(c)
	if !ok {
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, store.MaxFormDraftBytes+8<<10)
	var in store.FormDraft
	if err := c.ShouldBindJSON(&in); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			badRequest(c, "this draft is too large to save")
			return
		}
		badRequest(c, "invalid body")
		return
	}
	item, err := h.Repo.SaveFormDraft(c.Request.Context(), who.Subject, in)
	switch {
	case errors.Is(err, store.ErrInvalidInput):
		badRequest(c, err.Error())
	case errors.Is(err, pgx.ErrNoRows):
		notFound(c)
	case err != nil:
		apierr.JSONStatus(c, http.StatusInternalServerError, "save draft failed")
	default:
		c.JSON(http.StatusOK, item)
	}
}

// DeleteDraft answers DELETE /v1/drafts/:id for one of the caller's own.
func (h *API) DeleteDraft(c *gin.Context) {
	who, ok := requirePerson(c)
	if !ok {
		return
	}
	if err := h.Repo.DeleteFormDraft(c.Request.Context(), who.Subject, c.Param("id")); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "delete draft failed")
		return
	}
	c.Status(http.StatusNoContent)
}

var currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)

// DailyRates answers GET /v1/fx/daily?base=UGX&currencies=USD,EUR.
func (h *API) DailyRates(c *gin.Context) {
	base := strings.ToUpper(strings.TrimSpace(c.DefaultQuery("base", h.financeCurrency())))
	if !currencyCode.MatchString(base) {
		badRequest(c, "base must be a three-letter currency code")
		return
	}
	seen, currencies := map[string]bool{}, []string{}
	for _, raw := range strings.Split(c.DefaultQuery("currencies", "USD,EUR,GBP,KES"), ",") {
		cur := strings.ToUpper(strings.TrimSpace(raw))
		if currencyCode.MatchString(cur) && !seen[cur] && len(currencies) < 40 {
			seen[cur] = true
			currencies = append(currencies, cur)
		}
	}
	if len(currencies) == 0 {
		badRequest(c, "currencies must list three-letter currency codes")
		return
	}
	if h.FX == nil {
		apierr.JSONStatus(c, http.StatusServiceUnavailable, "exchange rates unavailable")
		return
	}
	daily, err := h.FX.Daily(c.Request.Context(), base, currencies)
	if errors.Is(err, fx.ErrUnavailable) {
		apierr.JSONStatus(c, http.StatusServiceUnavailable, "exchange rates unavailable")
		return
	}
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "exchange rates failed")
		return
	}
	c.JSON(http.StatusOK, daily)
}

// PushPublicKey answers GET /v1/push/public-key.
func (h *API) PushPublicKey(c *gin.Context) {
	if h.Push == nil {
		c.JSON(http.StatusOK, gin.H{"enabled": false, "publicKey": ""})
		return
	}
	key, err := h.Push.PublicKey(c.Request.Context())
	if err != nil {
		slog.Error("push: no key", "err", err)
		apierr.JSONStatus(c, http.StatusInternalServerError, "push keys unavailable")
		return
	}
	c.JSON(http.StatusOK, gin.H{"enabled": true, "publicKey": key})
}

type pushSubscriptionInput struct {
	Endpoint string `json:"endpoint"`
	Keys     struct {
		P256dh string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
}

// PushSubscribe answers POST /v1/push/subscriptions: alerts for the caller on
// this browser.
func (h *API) PushSubscribe(c *gin.Context) {
	who, ok := requirePerson(c)
	if !ok {
		return
	}
	var in pushSubscriptionInput
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	if err := push.CheckSubscription(in.Endpoint, in.Keys.P256dh, in.Keys.Auth); err != nil {
		badRequest(c, err.Error())
		return
	}
	ua := []rune(c.Request.UserAgent())
	err := h.Repo.SavePushSubscription(c.Request.Context(), store.PushSubscription{
		Endpoint: in.Endpoint, UserID: who.Subject, Email: who.Email,
		ApprovesQuotes: models.IsQuoteApprover(models.RoleFromGroups(who.Groups, who.IsSuperuser)),
		P256dh:         in.Keys.P256dh, Auth: in.Keys.Auth,
		UserAgent: string(ua[:min(len(ua), 300)]),
	})
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "save subscription failed")
		return
	}
	c.JSON(http.StatusOK, gin.H{"subscribed": true})
}

// PushUnsubscribe answers DELETE /v1/push/subscriptions?endpoint=: the caller
// signed out of, or turned alerts off on, that browser.
func (h *API) PushUnsubscribe(c *gin.Context) {
	who, ok := requirePerson(c)
	if !ok {
		return
	}
	endpoint := c.Query("endpoint")
	if endpoint == "" {
		badRequest(c, "endpoint is required")
		return
	}
	if err := h.Repo.DeletePushSubscription(c.Request.Context(), who.Subject, endpoint); err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "remove subscription failed")
		return
	}
	c.Status(http.StatusNoContent)
}

// PushTest answers POST /v1/push/test: a test alert to the caller's browsers.
func (h *API) PushTest(c *gin.Context) {
	who, ok := requirePerson(c)
	if !ok {
		return
	}
	if h.Push == nil {
		apierr.JSONStatus(c, http.StatusServiceUnavailable, "push notifications unavailable")
		return
	}
	ctx := c.Request.Context()
	subs, err := h.Repo.PushSubscriptionsForUser(ctx, who.Subject)
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "read subscriptions failed")
		return
	}
	if len(subs) == 0 {
		apierr.JSONStatus(c, http.StatusConflict, "turn alerts on for this browser first")
		return
	}
	sent, err := h.Push.Send(ctx, subs[:min(len(subs), 10)], push.Message{
		Title: "IAG CRM · test alert", Body: "Alerts work on this device, even with the CRM closed.",
		URL: "/settings", Tag: "push-test",
	})
	if err != nil {
		slog.Warn("push: test alert", "err", err)
	}
	if sent == 0 {
		apierr.JSONStatus(c, http.StatusBadGateway, "the test alert was not accepted by the browser's push service")
		return
	}
	c.JSON(http.StatusOK, gin.H{"targeted": len(subs), "sent": sent})
}

// tellOwner alerts a record's owner that someone else gave them the record.
// before is the owner it had, "" for a new record.
func (h *API) tellOwner(c *gin.Context, before, owner, title, name, ref, path string) {
	owner = strings.TrimSpace(owner)
	if h.Push == nil || owner == "" || strings.EqualFold(owner, before) || strings.EqualFold(owner, callerEmail(c)) {
		return
	}
	h.Push.ToOwner(owner, push.Message{Title: title, Body: labelled(ref, name), URL: recordPath(path, ref), Tag: title + " " + labelled(ref, name)})
}

// ownerBefore reads a record's owner ahead of a PATCH that may change it.
func (h *API) ownerBefore(c *gin.Context, table string, patch map[string]any) string {
	if _, ok := patch["owner"]; !ok || h.Push == nil {
		return ""
	}
	owner, _, _ := h.Repo.RecordOwner(c.Request.Context(), table, c.Param("id"))
	return owner
}

// tellQuoteStatus alerts approvers that a quote waits on them, or its owner
// that it was approved, when the status has just changed to that.
func (h *API) tellQuoteStatus(c *gin.Context, before string, q models.Quote) {
	if h.Push == nil || strings.EqualFold(before, q.Status) {
		return
	}
	m := push.Message{Body: labelled(q.Ref, q.Account), URL: recordPath("/crm/quotes?", q.Ref), Tag: "quote " + q.Status + " " + q.Ref}
	switch strings.ToLower(q.Status) {
	case models.QuoteStatusInReview:
		m.Title = "Quote needs approval"
		h.Push.ToQuoteApprovers(callerEmail(c), m)
	case models.QuoteStatusApproved:
		m.Title = "Quote approved"
		if !strings.EqualFold(q.Owner, callerEmail(c)) {
			h.Push.ToOwner(q.Owner, m)
		}
	}
}

func labelled(ref, name string) string {
	if ref == "" || name == "" {
		return ref + name
	}
	return ref + " · " + name
}

// recordPath opens the record by its number when it has one, else the list.
// path ends in "?" or "&" when it takes an id.
func recordPath(path, ref string) string {
	if ref != "" && strings.HasSuffix(path, "?") || ref != "" && strings.HasSuffix(path, "&") {
		return path + "id=" + url.QueryEscape(ref)
	}
	return strings.TrimRight(path, "?&")
}
