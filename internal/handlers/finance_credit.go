package handlers

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"

	"github.com/alvor-technologies/iag-platform-go/apierr"

	"github.com/iag/crm/backend/internal/financeclient"
)

// Finance holds the only real credit limit. The CRM shows it, and the old
// accounts.credit_limit column is read-only history (legacy_credit_limit).

const creditLimitsInFinance = "Credit limits are set in Finance. Open the account's credit panel to change it."

// sendsCreditLimit reports whether a request body carries a credit_limit. An
// empty value (null or "") is the same as not sending one.
func sendsCreditLimit(body map[string]any) bool {
	v, ok := body["credit_limit"]
	if !ok || v == nil {
		return false
	}
	if s, isStr := v.(string); isStr && strings.TrimSpace(s) == "" {
		return false
	}
	return true
}

// refuseCreditLimitWrite answers 422 when the body sets a credit limit.
// It returns true when it answered.
func refuseCreditLimitWrite(c *gin.Context, body map[string]any) bool {
	if !sendsCreditLimit(body) {
		return false
	}
	apierr.JSONStatus(c, http.StatusUnprocessableEntity, creditLimitsInFinance)
	return true
}

// refuseCreditLimitInBody reads the raw JSON body, refuses a credit_limit, and
// puts the body back so the normal binder still sees it. True means it answered.
func refuseCreditLimitInBody(c *gin.Context) bool {
	raw, err := io.ReadAll(c.Request.Body)
	if err != nil {
		badRequest(c, "invalid body")
		return true
	}
	c.Request.Body = io.NopCloser(bytes.NewReader(raw))
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return false // the binder reports malformed JSON in its own words
	}
	return refuseCreditLimitWrite(c, m)
}

type financeCreditLimit struct {
	Amount     string  `json:"amount"`
	Currency   string  `json:"currency"`
	ReviewDate *string `json:"review_date,omitempty"`
	RiskClass  string  `json:"risk_class,omitempty"`
	SetBy      string  `json:"set_by,omitempty"`
}

// GetAccountFinanceCredit answers GET /v1/accounts/:id/finance-credit: the
// Finance limit, exposure and headroom for the account's linked customer,
// read with the CRM's own Finance login. It never answers 5xx for Finance
// being down: the page shows "unavailable" instead.
func (h *API) GetAccountFinanceCredit(c *gin.Context) {
	ctx := c.Request.Context()
	acct, err := h.Repo.GetAccount(ctx, c.Param("id"))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "get account failed")
		return
	}
	if !enforceOwner(c, acct.Owner) {
		return
	}
	code := strings.ToUpper(strings.TrimSpace(acct.FinanceCustomerRef))
	if code == "" {
		c.JSON(http.StatusOK, gin.H{
			"linked": false, "customerCode": "", "limit": nil, "exposure": nil, "available": nil,
			"onHold": false, "holdMessage": "", "unavailable": false,
			"message": "Not linked to a Finance customer, so there is no credit limit.",
		})
		return
	}
	resp := gin.H{
		"linked": true, "customerCode": code, "limit": nil, "exposure": nil, "available": nil,
		"onHold": false, "holdMessage": "", "unavailable": false, "message": "",
	}
	// The hold comes from Finance's events, already in the CRM's database.
	if hold, held, herr := h.Repo.CreditHoldForAccount(ctx, acct.ID, ""); herr == nil && held {
		resp["onHold"], resp["holdMessage"] = true, hold.Message()
	}
	unavailable := func(msg string) {
		resp["unavailable"], resp["message"] = true, msg
		c.JSON(http.StatusOK, resp)
	}
	if !h.Finance.Enabled() {
		unavailable("Finance isn't connected to the CRM yet, so the credit limit can't be shown.")
		return
	}
	view, err := h.Finance.GetCreditLimit(ctx, code)
	if err != nil {
		var se *financeclient.StatusError
		switch {
		case errors.As(err, &se) && se.Status == http.StatusNotFound:
			unavailable("Finance has no customer with this code, so there is no credit limit to show.")
		case errors.As(err, &se) && se.Status == http.StatusServiceUnavailable:
			unavailable("Credit limits are not switched on in Finance yet.")
		default:
			slog.ErrorContext(ctx, "crm: finance credit limit read failed", "customer", code, "err", err)
			unavailable("Finance can't be reached just now, so the credit limit can't be shown. Please try again in a moment.")
		}
		return
	}
	if view.CustomerName != "" {
		resp["customerName"] = view.CustomerName
	}
	if view.Limit == nil || view.Limit.Limit == nil {
		resp["message"] = "No credit limit is set in Finance for this customer, so it is never checked or refused."
		c.JSON(http.StatusOK, resp)
		return
	}
	lim := view.Limit
	resp["limit"] = financeCreditLimit{
		Amount: *lim.Limit, Currency: lim.Currency, ReviewDate: lim.ReviewDate, RiskClass: lim.RiskClass, SetBy: lim.SetBy,
	}
	// Exposure is best effort: the limit still shows if it cannot be read.
	if ex, xerr := h.Finance.GetCreditExposure(ctx, code); xerr == nil {
		resp["exposure"], resp["available"] = ex.Exposure, ex.Available
		if ex.OverLimit {
			resp["message"] = "This customer is over its credit limit."
		}
	} else {
		slog.WarnContext(ctx, "crm: finance exposure read failed", "customer", code, "err", xerr)
		resp["message"] = "The limit is shown, but Finance's exposure couldn't be read just now."
	}
	c.JSON(http.StatusOK, resp)
}

type noFinanceCode struct {
	Code        string `json:"code"`
	Name        string `json:"name"`
	CreditLimit string `json:"credit_limit"`
}

// SuggestCreditLimitsToFinance answers POST /v1/admin/credit-limits/suggest-to-finance:
// every account with an old CRM credit limit and a Finance customer code is
// offered to Finance as a suggested limit (Finance's people accept or dismiss
// them; nothing is enforced). Idempotent: Finance ignores a repeat of the same
// (source, account, amount), so it can be run again safely.
func (h *API) SuggestCreditLimitsToFinance(c *gin.Context) {
	ctx := c.Request.Context()
	if !h.Finance.Enabled() {
		apierr.JSONStatus(c, http.StatusServiceUnavailable, "Finance isn't connected to the CRM yet, so nothing was sent.")
		return
	}
	rows, err := h.Repo.ListLegacyCreditLimits(ctx)
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "reading the old credit limits failed")
		return
	}
	out := gin.H{"considered": len(rows)}
	unlinked := []noFinanceCode{}
	unreferenced := []noFinanceCode{}
	batch := []financeclient.LimitSuggestion{}
	for _, r := range rows {
		item := noFinanceCode{Code: r.Code, Name: r.Name, CreditLimit: r.Amount}
		switch {
		case r.FinanceCustomerRef == "":
			unlinked = append(unlinked, item)
		case r.Code == "":
			// Finance dedupes on the account's readable code; without one there
			// is nothing safe to key on (never the database id).
			unreferenced = append(unreferenced, item)
		default:
			batch = append(batch, financeclient.LimitSuggestion{
				CustomerCode: r.FinanceCustomerRef, Amount: r.Amount, Currency: strings.ToUpper(r.Currency),
				SourceRef: r.Code, Note: "Credit limit typed into the CRM account " + r.Code + " (" + r.Name + ") before limits moved to Finance.",
			})
		}
	}
	out["no_finance_code"], out["no_account_code"] = unlinked, unreferenced
	created, skipped, batches := 0, 0, 0
	unknown := []string{}
	for start := 0; start < len(batch); start += financeclient.MaxSuggestionBatch {
		end := min(start+financeclient.MaxSuggestionBatch, len(batch))
		res, err := h.Finance.SuggestLimits(ctx, batch[start:end])
		if err != nil {
			slog.ErrorContext(ctx, "crm: suggest limits to finance failed", "err", err)
			msg := "Finance couldn't take the suggested limits just now. What was already sent is kept; run this again to send the rest."
			var se *financeclient.StatusError
			if errors.As(err, &se) && se.Status >= 400 && se.Status < 500 && se.Message != "" {
				msg = "Finance refused the suggested limits: " + se.Message
			}
			apierr.JSONWith(c, http.StatusBadGateway, msg, gin.H{"sent": start, "created": created, "skipped": skipped, "batches": batches})
			return
		}
		batches++
		created += res.Created
		skipped += res.Skipped
		unknown = append(unknown, res.UnknownCustomers...)
	}
	out["sent"], out["created"], out["skipped"], out["batches"], out["unknownCustomers"] = len(batch), created, skipped, batches, unknown
	h.recordAudit(c, "CreditLimitsSuggested", "Old CRM credit limits suggested to Finance")
	c.JSON(http.StatusOK, out)
}
