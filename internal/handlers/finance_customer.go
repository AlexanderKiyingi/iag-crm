package handlers

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"

	"github.com/alvor-technologies/iag-platform-go/apierr"

	"github.com/iag/crm/backend/internal/store"
)

// FinanceCustomersList answers GET /v1/finance/customers: finance's customers,
// for linking an account to one. Read only; finance owns them. It reads with
// the CRM's own login, as sales users may hold no finance permission.
func (h *API) FinanceCustomersList(c *gin.Context) {
	if h.Finance == nil || !h.Finance.Enabled() {
		c.JSON(http.StatusOK, gin.H{"data": []any{}, "connected": false})
		return
	}
	items, err := h.Finance.ListCustomers(c.Request.Context())
	if err != nil {
		slog.ErrorContext(c.Request.Context(), "finance customers unavailable", "err", err)
		apierr.JSONStatus(c, http.StatusBadGateway, "finance customers unavailable")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": items, "connected": true})
}

// PutAccountFinanceCustomer answers PUT /v1/accounts/:id/finance-customer: a
// person says which finance customer the account is ({"code": "CUS-0010"}), or
// removes the link ({"code": ""}). The code must be one finance has, and is
// stored as finance spells it. Several accounts may share a customer.
func (h *API) PutAccountFinanceCustomer(c *gin.Context) {
	if !h.ownerMayWrite(c, "crm_accounts") {
		return
	}
	var body struct {
		Code *string `json:"code"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.Code == nil {
		badRequest(c, "Send the Finance customer's code, or an empty code to remove the link.")
		return
	}
	ctx := c.Request.Context()
	code := strings.TrimSpace(*body.Code)
	if code != "" {
		if h.Finance == nil || !h.Finance.Enabled() {
			apierr.JSONStatus(c, http.StatusServiceUnavailable, "Finance isn't connected to the CRM yet, so an account can't be linked.")
			return
		}
		customers, err := h.Finance.ListCustomers(ctx)
		if err != nil {
			slog.ErrorContext(ctx, "finance customers unavailable", "err", err)
			apierr.JSONStatus(c, http.StatusBadGateway, "Finance can't be reached just now, so the link was not saved.")
			return
		}
		found := ""
		for _, cu := range customers {
			if strings.EqualFold(cu.Code, code) {
				found = cu.Code
				break
			}
		}
		if found == "" {
			apierr.JSONStatus(c, http.StatusUnprocessableEntity, "Finance has no active customer with this code.")
			return
		}
		code = found
	}
	item, err := h.Repo.PatchAccount(ctx, c.Param("id"), map[string]any{"finance_customer_ref": code})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "linking the account failed")
		return
	}
	did := "unlinked from its Finance customer"
	if code != "" {
		did = "linked to Finance customer " + code
	}
	h.recordAudit(c, "AccountUpdated", store.AuditDetail("account", item.ID, did))
	c.JSON(http.StatusOK, item)
}
