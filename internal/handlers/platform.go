package handlers

import (
	"github.com/alvor-technologies/iag-platform-go/approvalchain/chainstore"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/alvor-technologies/iag-platform-go/apierr"
	"github.com/iag/crm/backend/internal/aiclient"
	"github.com/iag/crm/backend/internal/auth"
	"github.com/iag/crm/backend/internal/bridge"
	"github.com/iag/crm/backend/internal/config"
	"github.com/iag/crm/backend/internal/contractsclient"
	"github.com/iag/crm/backend/internal/dmsclient"
	"github.com/iag/crm/backend/internal/events"
	"github.com/iag/crm/backend/internal/financeclient"
	"github.com/iag/crm/backend/internal/fx"
	"github.com/iag/crm/backend/internal/integrations"
	"github.com/iag/crm/backend/internal/middleware"
	"github.com/iag/crm/backend/internal/models"
	"github.com/iag/crm/backend/internal/procurementclient"
	"github.com/iag/crm/backend/internal/push"
	"github.com/iag/crm/backend/internal/store"
	"github.com/iag/crm/backend/internal/usersclient"
)

type API struct {
	Repo         *store.Repository
	Cfg          config.Config
	Events       *events.Bus
	Finance      *financeclient.Client
	Users        *usersclient.Client
	DMS          *dmsclient.Client
	Contracts    *contractsclient.Client
	AI           *aiclient.Client
	Bridge       *bridge.Service
	Integrations *integrations.Service
	Procurement  *procurementclient.Client
	// Chains holds the approval chains when APPROVAL_CHAINS_FROM_DB is on;
	// nil keeps the rules in code.
	Chains *chainstore.Store
	FX     *fx.Service
	// Push sends browser alerts; nil sends none.
	Push *push.Service
}

func listOpts(c *gin.Context) store.ListOpts {
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "50"))
	offset, _ := strconv.Atoi(c.DefaultQuery("offset", "0"))
	return store.ListOpts{
		Limit:     limit,
		Offset:    offset,
		Owner:     c.Query("owner"),
		Stage:     c.Query("stage"),
		Status:    c.Query("status"),
		Search:    c.Query("q"),
		Type:      c.Query("type"),
		AccountID: c.Query("account_id"),
		DealID:    c.Query("deal_id"),
		ContactID: c.Query("contact_id"),
		LeadID:    c.Query("lead_id"),
	}
}

// scopedListOpts is the only way a handler should build ListOpts for a table
// that carries an owner.
//
// The scope goes in ScopeOwner, never in Owner. Owner is the caller's own
// ?owner= filter, and the previous version assigned the rep's email to it only
// when the query string had left it blank — so `GET /deals?owner=someone@else`
// simply skipped the scoping and returned another rep's pipeline. The control
// was defeated by the very parameter it depended on, which is worse than no
// control at all because it reads as if one is present.
//
// Now the two are separate and the store ANDs them: a rep may filter within
// their own records and cannot widen beyond them, whatever they pass.
func scopedListOpts(c *gin.Context) store.ListOpts {
	opts := listOpts(c)
	opts.ScopeOwner = viewerScope(c)
	return opts
}

// viewerScope returns the owner value a caller is confined to, or "" when they
// may see everything.
//
// Empty means unrestricted, so a caller with no claims at all (service-to-service,
// or a route mounted without auth) is not silently narrowed to nothing —
// authentication is the middleware's job, and returning zero rows here would
// mask a misconfiguration rather than surface it.
func viewerScope(c *gin.Context) string {
	claims, ok := middleware.Claims(c)
	if !ok || claims == nil {
		return ""
	}
	if !models.IsScopedRole(models.RoleFromGroups(claims.Groups, claims.IsSuperuser)) {
		return ""
	}
	return strings.TrimSpace(claims.Email)
}

// enforceOwner applies the same row-level scoping as scopedListOpts to a single
// fetched record. When the caller is a sales_rep and the record is owned by
// someone else, it responds 404 (don't leak existence) and returns false so the
// handler stops. Managers/superusers are unrestricted, and records with no owner
// are left visible. This is access control by sales-rep ownership, not tenancy.
func enforceOwner(c *gin.Context, ownerEmail string) bool {
	claims, ok := middleware.Claims(c)
	if !ok || claims == nil {
		return true
	}
	if !models.IsScopedRole(models.RoleFromGroups(claims.Groups, claims.IsSuperuser)) {
		return true
	}
	if ownerEmail != "" && claims.Email != "" && ownerEmail != claims.Email {
		notFound(c)
		return false
	}
	return true
}

func paginated[T any](c *gin.Context, data []T, total int) {
	opts := scopedListOpts(c)
	c.JSON(http.StatusOK, models.Paginated[T]{
		Data: data,
		// The applied limit, not the requested one — see store.ClampLimit.
		Meta: models.ListMeta{Total: total, Limit: store.ClampLimit(opts.Limit), Offset: opts.Offset},
	})
}

func badRequest(c *gin.Context, msg string) {
	apierr.JSONStatus(c, http.StatusBadRequest, msg)
}

func notFound(c *gin.Context) {
	apierr.JSONStatus(c, http.StatusNotFound, "not found")
}

func (h *API) Health(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"status": "ok", "service": "crm"})
}

func (h *API) Ready(c *gin.Context) {
	if err := h.Repo.Ping(c.Request.Context()); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"status": "degraded", "database": false})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "database": true})
}

func (h *API) Notifications(c *gin.Context) {
	items, err := h.Repo.LiveNotifications(c.Request.Context(), 9, viewerScope(c))
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "notifications failed")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": items})
}

func (h *API) Search(c *gin.Context) {
	q := c.Query("q")
	if q == "" {
		badRequest(c, "q is required")
		return
	}
	items, err := h.Repo.GlobalSearch(c.Request.Context(), q, 25, viewerScope(c))
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "search failed")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": items})
}

func (h *API) Overview(c *gin.Context) {
	rangeKey := c.DefaultQuery("range", "week")
	metrics, err := h.Repo.ComputeOverviewMetrics(c.Request.Context(), rangeKey)
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "overview failed")
		return
	}
	// metrics stay company-wide (range KPIs, not records); the pipeline summary
	// beside them follows the caller's scope like the board does.
	summary, err := h.Repo.PipelineSummary(c.Request.Context(), viewerScope(c))
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "overview failed")
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"range":    rangeKey,
		"metrics":  metrics,
		"pipeline": summary,
	})
}

// PipelineBoard is the kanban. A scoped caller (sales rep) sees only their own
// deals whatever ?owner= says: the query used to be passed straight through, so
// a rep saw every rep's pipeline by default and could pick any other rep's with
// ?owner=. The summary is scoped the same way. Unscoped callers keep ?owner= as
// a filter.
//
// Each column carries count/amount/weighted_sum over all its deals, plus
// shown (deals returned, capped at column_cap) and truncated.
func (h *API) PipelineBoard(c *gin.Context) {
	scope := viewerScope(c)
	owner := c.Query("owner")
	if scope != "" {
		owner = ""
	}
	cols, err := h.Repo.PipelineBoard(c.Request.Context(), owner, scope)
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "pipeline failed")
		return
	}
	summary, _ := h.Repo.PipelineSummary(c.Request.Context(), scope)
	c.JSON(http.StatusOK, gin.H{"columns": cols, "summary": summary, "column_cap": store.PipelineBoardCap})
}

func (h *API) BridgeStatus(c *gin.Context) {
	c.JSON(http.StatusOK, h.Repo.BridgeStatus(c.Request.Context()))
}

func (h *API) Sync(c *gin.Context) {
	h.recordAudit(c, "BridgeSync", "POST /bridge/sync")
	var res bridge.Result
	var err error
	if h.Bridge != nil {
		res, err = h.Bridge.Sync(c.Request.Context())
	} else {
		_ = h.Repo.AppendBridgeSyncLog(c.Request.Context(), "Bridge service not configured")
		res.Status = "unconfigured"
	}
	if err != nil {
		apierr.JSONStatus(c, http.StatusBadGateway, "dms sync failed")
		return
	}
	if h.Events != nil {
		h.Events.PublishCommercial(c.Request.Context(), events.TypeBridgeSynced, map[string]any{
			"trigger":          "user",
			"user":             auth.ActorName(c),
			"outlets_fetched":  res.OutletsFetched,
			"outlets_upserted": res.OutletsUpserted,
			"pending_created":  res.PendingCreated,
		}, "bridge")
	}
	c.JSON(http.StatusOK, res)
}

// ownerMayWrite applies enforceOwner to a write addressed by :id, so a scoped
// sales rep cannot update or delete another rep's record by guessing its id.
// Unknown ids pass through: the write itself then answers 404.
func (h *API) ownerMayWrite(c *gin.Context, table string) bool {
	if viewerScope(c) == "" {
		return true
	}
	owner, found, err := h.Repo.RecordOwner(c.Request.Context(), table, c.Param("id"))
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "ownership check failed")
		return false
	}
	if !found {
		return true
	}
	return enforceOwner(c, owner)
}
