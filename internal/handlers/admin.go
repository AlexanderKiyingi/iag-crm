package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alvor-technologies/iag-platform-go/apierr"
	"github.com/iag/crm/backend/internal/auth"
	"github.com/iag/crm/backend/internal/bridge"
	"github.com/iag/crm/backend/internal/events"
	"github.com/iag/crm/backend/internal/middleware"
	"github.com/iag/crm/backend/internal/models"
	"github.com/iag/crm/backend/internal/seoaudit"
)

func (h *API) permissionContext(c *gin.Context) models.PermissionContext {
	sess := h.sessionFromContext(c)
	role, _ := sess["role"].(string)
	email, _ := sess["email"].(string)
	name, _ := sess["name"].(string)
	perms, _ := sess["permissions"].([]string)
	isStaff, isSuper := false, false
	if claims, ok := middleware.Claims(c); ok && claims != nil {
		isStaff = claims.IsStaff
		isSuper = claims.IsSuperuser
		if len(perms) == 0 {
			perms = claims.Permissions
		}
	}
	return models.PermissionContext{
		Role:           role,
		Email:          email,
		Name:           name,
		Permissions:    perms,
		CanMutate:      models.CanMutateRole(role, perms) || isSuper,
		CanManageAdmin: models.CanManageAdmin(perms, isStaff, isSuper),
		IsStaff:        isStaff || isSuper,
	}
}

func (h *API) PermissionsBuiltin(c *gin.Context) {
	c.JSON(http.StatusOK, models.BuiltinRolesPermissions())
}

func (h *API) PermissionsCheck(c *gin.Context) {
	var in models.PermissionCheckInput
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	allowed := make(map[string]bool, len(in.Keys))
	for _, key := range in.Keys {
		allowed[key] = auth.HasPerm(c, key)
	}
	c.JSON(http.StatusOK, models.PermissionCheckResult{Allowed: allowed})
}

func (h *API) PermissionsMeEnhanced(c *gin.Context) {
	c.JSON(http.StatusOK, h.permissionContext(c))
}

func (h *API) recordAudit(c *gin.Context, action, detail string) {
	if h.Repo == nil {
		return
	}
	_, _ = h.Repo.AppendAudit(c.Request.Context(), action, detail, auth.ActorName(c))
}

func (h *API) ListAudit(c *gin.Context) {
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "50"))
	items, total, err := h.Repo.ListAudit(c.Request.Context(), limit)
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "audit list failed")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": items, "meta": gin.H{"total": total, "limit": limit}})
}

func (h *API) GetAuditEntry(c *gin.Context) {
	item, err := h.Repo.GetAudit(c.Request.Context(), c.Param("id"))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "audit get failed")
		return
	}
	c.JSON(http.StatusOK, item)
}

func (h *API) AppendAuditEntry(c *gin.Context) {
	var in struct {
		Action string `json:"action"`
		Detail string `json:"detail"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || in.Action == "" {
		badRequest(c, "action is required")
		return
	}
	entry, err := h.Repo.AppendAudit(c.Request.Context(), in.Action, in.Detail, auth.ActorName(c))
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "audit append failed")
		return
	}
	c.JSON(http.StatusCreated, entry)
}

func (h *API) AdminAuditLogs(c *gin.Context) {
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "50"))
	items, total, err := h.Repo.ListAPIAuditLogs(c.Request.Context(), limit)
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "api audit failed")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": items, "meta": gin.H{"total": total}})
}

func (h *API) AdminMonitoringSummary(c *gin.Context) {
	busEnabled := h.Events != nil && h.Events.Enabled()
	summary, err := h.Repo.MonitoringSummaryWithBus(c.Request.Context(), busEnabled)
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "monitoring failed")
		return
	}
	c.JSON(http.StatusOK, summary)
}

func (h *API) AdminMonitoringActivity(c *gin.Context) {
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "30"))
	items, err := h.Repo.APIMonitoringActivity(c.Request.Context(), limit)
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "activity failed")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": items})
}

func (h *API) AdminMonitoringBridge(c *gin.Context) {
	status := h.Repo.BridgeStatus(c.Request.Context())
	streams, _ := h.Repo.ListBridgeStreams(c.Request.Context())
	pending, total, _ := h.Repo.ListPendingImports(c.Request.Context())
	c.JSON(http.StatusOK, gin.H{
		"status":  status,
		"streams": streams,
		"pending": gin.H{"data": pending, "total": total},
	})
}

// AdminBridgeSync runs the DMS outlet sync. ?relink=1 also re-announces every
// outlet to DMS (crm.outlet.synced), for links it never recorded; run it once
// after first enabling the link.
func (h *API) AdminBridgeSync(c *gin.Context) {
	relink := c.Query("relink") == "1" || c.Query("relink") == "true"
	what := "Admin POST /admin/bridge/sync"
	if relink {
		what += "?relink=1"
	}
	h.recordAudit(c, "BridgeSync", what)
	var res bridge.Result
	var err error
	if h.Bridge != nil {
		if relink {
			res, err = h.Bridge.Relink(c.Request.Context())
		} else {
			res, err = h.Bridge.Sync(c.Request.Context())
		}
	}
	if err != nil {
		apierr.JSONStatus(c, http.StatusBadGateway, "dms sync failed")
		return
	}
	if h.Events != nil {
		h.Events.PublishCommercial(c.Request.Context(), events.TypeBridgeSynced, map[string]any{
			"trigger": "admin", "user": auth.ActorName(c),
			"outlets_fetched": res.OutletsFetched, "outlets_upserted": res.OutletsUpserted,
		}, "bridge")
	}
	c.JSON(http.StatusOK, res)
}

func (h *API) PlatformStatus(c *gin.Context) {
	busEnabled := h.Events != nil && h.Events.Enabled()
	dbOK := h.Repo.Ping(c.Request.Context()) == nil
	body := gin.H{
		"service":           h.Cfg.ServiceName,
		"database":          dbOK,
		"event_bus_enabled": busEnabled,
		"audience":          h.Cfg.Audience,
	}
	// Which migrations the database has actually had applied. `database: true`
	// only says the connection works; it says nothing about whether the schema
	// matches the binary reading it. When a deploy ships a migration and the
	// code using its columns together, and migrations are not applied on deploy,
	// the service stays up and healthy while every query naming a new column
	// 500s — and there is no way to see that from the outside. This is that way.
	if status, err := h.Repo.SchemaStatus(c.Request.Context()); err == nil {
		body["latest_migration"] = status.LatestMigration
		body["applied_migrations"] = status.AppliedMigrations
	} else {
		body["latest_migration"] = "unknown"
	}
	c.JSON(http.StatusOK, body)
}

func (h *API) GetLoyaltyTierRules(c *gin.Context) {
	rules, err := h.Repo.GetLoyaltyTierRules(c.Request.Context())
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "tier rules failed")
		return
	}
	c.JSON(http.StatusOK, rules)
}

func (h *API) PutLoyaltyTierRules(c *gin.Context) {
	var in map[string]any
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	var rules map[string]any
	if err := h.Repo.WithinTx(c.Request.Context(), func(ctx context.Context) error {
		var e error
		rules, e = h.Repo.PutLoyaltyTierRules(ctx, in, auth.ActorName(c))
		if e != nil {
			return e
		}
		if h.Events != nil {
			return h.Events.EnqueueCommercial(ctx, "crm.loyalty.tier_rules.saved", map[string]any{
				"name": rules["name"],
			}, "loyalty")
		}
		return nil
	}); err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "tier rules update failed")
		return
	}
	h.recordAudit(c, "TierRulesSaved", "Updated Pearl Club tier thresholds")
	c.JSON(http.StatusOK, rules)
}

// seoAuditor fetches user-supplied URLs behind the SSRF guard in
// internal/seoaudit. seoAuditSlots caps concurrent audits so the endpoint
// cannot be used to fan out outbound requests.
var (
	seoAuditor    = seoaudit.New()
	seoAuditSlots = make(chan struct{}, 4)
)

// seoAuditBudget bounds a whole audit: page fetch plus robots.txt and
// sitemap.xml, each with its own shorter timeout.
const seoAuditBudget = 30 * time.Second

// PostSEOAudit starts a single-page on-page audit of `url` and returns a job
// id to poll at GET /seo/audit/:id. `keyword` (or `keyword_id`, a
// crm_seo_keywords row whose landing page is used when `url` is blank) adds a
// check that the term appears in the title, h1 and meta description.
func (h *API) PostSEOAudit(c *gin.Context) {
	var in struct {
		URL       string `json:"url"`
		Keyword   string `json:"keyword"`
		KeywordID string `json:"keyword_id"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	in.URL = strings.TrimSpace(in.URL)
	in.Keyword = strings.TrimSpace(in.Keyword)
	if id := strings.TrimSpace(in.KeywordID); id != "" {
		term, landing, err := h.Repo.SEOKeywordTarget(c.Request.Context(), id)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				badRequest(c, "keyword_id not found")
				return
			}
			apierr.JSONStatus(c, http.StatusInternalServerError, "could not load keyword")
			return
		}
		if in.Keyword == "" {
			in.Keyword = term
		}
		if in.URL == "" {
			in.URL = strings.TrimSpace(landing)
		}
	}
	target, err := seoAuditor.ParseTarget(in.URL)
	if err != nil {
		badRequest(c, err.Error())
		return
	}
	select {
	case seoAuditSlots <- struct{}{}:
	default:
		apierr.JSONStatus(c, http.StatusTooManyRequests, "too many audits running; try again shortly")
		return
	}
	jobID := uuid.NewString()
	url := target.String()
	if err := h.Repo.CreateSEOAuditJob(c.Request.Context(), jobID, url, in.Keyword); err != nil {
		<-seoAuditSlots
		apierr.JSONStatus(c, http.StatusInternalServerError, "could not start audit")
		return
	}
	keyword := in.Keyword
	go func() {
		defer func() { <-seoAuditSlots }()
		ctx, cancel := context.WithTimeout(context.Background(), seoAuditBudget)
		defer cancel()
		defer func() {
			if p := recover(); p != nil {
				slog.Error("seo audit panic", "job", jobID, "panic", p)
				_ = h.Repo.FailSEOAuditJob(ctx, jobID, "the audit failed unexpectedly")
			}
		}()
		rep, err := seoAuditor.Run(ctx, url, keyword)
		if err != nil {
			if ferr := h.Repo.FailSEOAuditJob(ctx, jobID, err.Error()); ferr != nil {
				slog.Error("seo audit: record failure", "job", jobID, "err", ferr)
			}
			return
		}
		if cerr := h.Repo.CompleteSEOAuditJob(ctx, jobID, rep.Score, rep.Findings, rep); cerr != nil {
			slog.Error("seo audit: record result", "job", jobID, "err", cerr)
		}
	}()
	h.recordAudit(c, "SEOAudit", "Triggered SEO audit for "+url)
	c.JSON(http.StatusAccepted, gin.H{"job_id": jobID, "status": "running", "url": url, "keyword": in.Keyword})
}
