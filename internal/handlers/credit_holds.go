package handlers

import (
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/iag/crm/backend/internal/models"

	"github.com/alvor-technologies/iag-platform-go/apierr"
)

// refuseIfOnCreditHold writes a 409 and returns true when Finance has the
// account's customer on credit hold. It guards the points where a sale is
// committed (signing a quote, marking a deal won), never existing records.
// Off unless FINANCE_CREDIT_HOLD_ENABLED. If the hold cannot be read the
// action goes ahead (fail open): a database fault must not stop all selling.
func (h *API) refuseIfOnCreditHold(c *gin.Context, accountID, accountName string) bool {
	if !h.Cfg.FinanceCreditHoldEnabled {
		return false
	}
	hold, held, err := h.Repo.CreditHoldForAccount(c.Request.Context(), accountID, accountName)
	if err != nil {
		slog.ErrorContext(c.Request.Context(), "crm: credit hold check failed", "err", err)
		return false
	}
	if !held {
		return false
	}
	apierr.JSONWith(c, http.StatusConflict, hold.Message(), gin.H{"credit_hold": hold})
	return true
}

// GetCreditHold answers GET /v1/credit-holds/:code (a Finance customer code).
func (h *API) GetCreditHold(c *gin.Context) {
	hold, err := h.Repo.CreditHoldFor(c.Request.Context(), c.Param("code"))
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "credit hold lookup failed")
		return
	}
	c.JSON(http.StatusOK, gin.H{"enforced": h.Cfg.FinanceCreditHoldEnabled, "hold": hold})
}

// ListCreditHolds answers GET /v1/credit-holds: customers now on hold.
func (h *API) ListCreditHolds(c *gin.Context) {
	items, err := h.Repo.ListCreditHolds(c.Request.Context())
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "credit hold lookup failed")
		return
	}
	c.JSON(http.StatusOK, gin.H{"enforced": h.Cfg.FinanceCreditHoldEnabled, "data": items})
}

// GetAccountCreditHold answers GET /v1/accounts/:id/credit-hold. on_hold is
// false for an account with no Finance customer ref.
func (h *API) GetAccountCreditHold(c *gin.Context) {
	hold, held, err := h.Repo.CreditHoldForAccount(c.Request.Context(), c.Param("id"), "")
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "credit hold lookup failed")
		return
	}
	resp := gin.H{"enforced": h.Cfg.FinanceCreditHoldEnabled, "on_hold": held}
	if held {
		resp["hold"] = hold
		resp["message"] = hold.Message()
		resp["warning"] = hold.WarningMessage()
	}
	c.JSON(http.StatusOK, resp)
}

// CreditHoldWarning is the non-blocking notice attached to quote responses.
type CreditHoldWarning struct {
	OnHold  bool   `json:"on_hold"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

// quoteView is a quote plus, when its account is on Finance credit hold, a
// warning. Creating and editing quotes is never refused for a hold.
type quoteView struct {
	models.Quote
	CreditHold *CreditHoldWarning `json:"credit_hold,omitempty"`
}

// withCreditHoldWarning returns the quote with the warning when the switch is
// on and the account is held. A failed lookup just omits the warning.
func (h *API) withCreditHoldWarning(c *gin.Context, q models.Quote) quoteView {
	v := quoteView{Quote: q}
	if !h.Cfg.FinanceCreditHoldEnabled {
		return v
	}
	hold, held, err := h.Repo.CreditHoldForAccount(c.Request.Context(), q.AccountID, q.Account)
	if err != nil {
		slog.ErrorContext(c.Request.Context(), "crm: credit hold check failed", "err", err)
		return v
	}
	if held {
		v.CreditHold = &CreditHoldWarning{OnHold: true, Reason: hold.Reason, Message: hold.WarningMessage()}
	}
	return v
}
