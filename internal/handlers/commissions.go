package handlers

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"

	"github.com/alvor-technologies/iag-platform-go/apierr"
	"github.com/iag/crm/backend/internal/auth"
	"github.com/iag/crm/backend/internal/models"
	"github.com/iag/crm/backend/internal/store"
)

// Commission permission codes. Both are registered in
// models.PermissionDescriptors and granted by iag-authentication's CRM bundles.
const (
	PermCommissionsRead   = "commissions.read"
	PermCommissionsManage = "commissions.manage"
)

// commissionScope decides whose accruals the caller may read.
//
// commissions.manage sees everyone. Otherwise the deals rule applies
// (viewerScope): a role-scoped caller (sales rep) sees only accruals whose
// owner is their own email, everyone else is unrestricted. One difference from
// viewerScope: a scoped caller whose token carries no email is denied rather
// than widened, because this is pay data — deny=true means "answer empty".
func commissionScope(c *gin.Context) (scope string, deny bool) {
	if auth.HasPerm(c, PermCommissionsManage) {
		return "", false
	}
	if !callerIsScoped(c) {
		return "", false
	}
	email := callerEmail(c)
	return email, email == ""
}

func commissionFilter(c *gin.Context) store.CommissionFilter {
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "50"))
	offset, _ := strconv.Atoi(c.DefaultQuery("offset", "0"))
	return store.CommissionFilter{
		Period:  c.Query("period"),
		OwnerID: c.Query("owner_id"),
		Status:  c.Query("status"),
		Limit:   limit,
		Offset:  offset,
	}
}

// commissionErr maps store errors onto the service's status codes.
func commissionErr(c *gin.Context, err error, fallback string) {
	switch {
	case errors.Is(err, store.ErrInvalidInput):
		badRequest(c, err.Error())
	case errors.Is(err, pgx.ErrNoRows):
		msg := strings.TrimSuffix(err.Error(), ": "+pgx.ErrNoRows.Error())
		if msg == pgx.ErrNoRows.Error() {
			msg = "not found"
		}
		apierr.JSONStatus(c, http.StatusNotFound, msg)
	case errors.Is(err, store.ErrConflict):
		apierr.JSONStatus(c, http.StatusConflict, err.Error())
	default:
		apierr.JSONStatus(c, http.StatusInternalServerError, fallback)
	}
}

// ---------------------------------------------------------------------------
// Plans
// ---------------------------------------------------------------------------

func (h *API) ListCommissionPlans(c *gin.Context) {
	items, err := h.Repo.ListCommissionPlans(c.Request.Context())
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "list commission plans failed")
		return
	}
	paginated(c, items, len(items))
}

func (h *API) CreateCommissionPlan(c *gin.Context) {
	var body map[string]any
	if err := c.ShouldBindJSON(&body); err != nil {
		badRequest(c, "invalid body")
		return
	}
	item, err := h.Repo.CreateCommissionPlan(c.Request.Context(), body)
	if err != nil {
		commissionErr(c, err, "create commission plan failed")
		return
	}
	h.recordAudit(c, "CommissionPlanCreated", store.AuditDetail("commission_plan", h.auditLabel(c, "commission_plan", item.ID),
		fmt.Sprintf("%s %.4g%%", item.Name, item.RatePct)))
	c.JSON(http.StatusCreated, item)
}

func (h *API) PatchCommissionPlan(c *gin.Context) {
	var body map[string]any
	if err := c.ShouldBindJSON(&body); err != nil {
		badRequest(c, "invalid body")
		return
	}
	item, err := h.Repo.PatchCommissionPlan(c.Request.Context(), c.Param("id"), body)
	if err != nil {
		commissionErr(c, err, "update commission plan failed")
		return
	}
	h.recordAudit(c, "CommissionPlanUpdated", store.AuditDetail("commission_plan", h.auditLabel(c, "commission_plan", item.ID), "updated"))
	c.JSON(http.StatusOK, item)
}

func (h *API) DeleteCommissionPlan(c *gin.Context) {
	label := h.auditLabel(c, "commission_plan", c.Param("id")) // read before the row is gone
	if err := h.Repo.DeleteCommissionPlan(c.Request.Context(), c.Param("id")); err != nil {
		commissionErr(c, err, "delete commission plan failed")
		return
	}
	h.recordAudit(c, "CommissionPlanDeleted", store.AuditDetail("commission_plan", label, "deleted"))
	c.Status(http.StatusNoContent)
}

// ---------------------------------------------------------------------------
// Accruals
// ---------------------------------------------------------------------------

func (h *API) ListCommissions(c *gin.Context) {
	f := commissionFilter(c)
	scope, deny := commissionScope(c)
	if _, _, err := store.ParseCommissionPeriod(f.Period); err != nil {
		badRequest(c, err.Error())
		return
	}
	if f.Status != "" && !models.InVocab(f.Status, store.CommissionStatuses) {
		badRequest(c, models.VocabError("status", store.CommissionStatuses))
		return
	}
	if deny {
		paginated(c, []store.Commission{}, 0)
		return
	}
	f.ScopeOwner = scope
	items, total, err := h.Repo.ListCommissions(c.Request.Context(), f)
	if err != nil {
		commissionErr(c, err, "list commissions failed")
		return
	}
	paginated(c, items, total)
}

func (h *API) CommissionSummary(c *gin.Context) {
	f := commissionFilter(c)
	scope, deny := commissionScope(c)
	if _, _, err := store.ParseCommissionPeriod(f.Period); err != nil {
		badRequest(c, err.Error())
		return
	}
	if deny {
		paginated(c, []store.CommissionSummaryRow{}, 0)
		return
	}
	f.ScopeOwner = scope
	rows, err := h.Repo.CommissionSummary(c.Request.Context(), f)
	if err != nil {
		commissionErr(c, err, "commission summary failed")
		return
	}
	paginated(c, rows, len(rows))
}

func (h *API) ApproveCommission(c *gin.Context) {
	by := callerEmail(c)
	if by == "" {
		by = auth.ActorName(c)
	}
	item, err := h.Repo.ApproveCommission(c.Request.Context(), c.Param("id"), by)
	if err != nil {
		commissionErr(c, err, "approve commission failed")
		return
	}
	h.recordAudit(c, "CommissionApproved", store.AuditDetail("commission", h.auditLabel(c, "commission", item.ID),
		fmt.Sprintf("%s %.2f %s", item.OwnerID, item.Amount, item.Currency)))
	c.JSON(http.StatusOK, item)
}

func (h *API) PayCommissions(c *gin.Context) {
	var in struct {
		IDs       []string `json:"ids"`
		PayoutRef string   `json:"payout_ref"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "body must be {\"ids\": [...], \"payout_ref\": \"...\"}")
		return
	}
	items, err := h.Repo.PayCommissions(c.Request.Context(), in.IDs, in.PayoutRef)
	if err != nil {
		commissionErr(c, err, "pay commissions failed")
		return
	}
	h.recordAudit(c, "CommissionsPaid", store.AuditDetail("commission", strings.TrimSpace(in.PayoutRef),
		fmt.Sprintf("%d paid", len(items))))
	c.JSON(http.StatusOK, gin.H{"data": items})
}

func (h *API) SyncCommissions(c *gin.Context) {
	res, err := h.Repo.SyncCommissions(c.Request.Context())
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "commission sync failed")
		return
	}
	h.recordAudit(c, "CommissionsSynced", store.AuditDetail("commission", "sync",
		fmt.Sprintf("scanned %d, created %d, no plan %d", res.Scanned, res.Created, res.NoPlan)))
	c.JSON(http.StatusOK, res)
}
