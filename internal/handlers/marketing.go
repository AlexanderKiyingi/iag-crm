package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/iag/crm/backend/internal/events"
	"github.com/iag/crm/backend/internal/middleware"
	"github.com/iag/crm/backend/internal/models"
	"github.com/iag/crm/backend/internal/store"
	"github.com/alvor-technologies/iag-platform-go/apierr"
)

func (h *API) sessionFromContext(c *gin.Context) map[string]any {
	role := "md"
	email := "dev@iag.local"
	name := "Developer"
	perms := []string{}
	if claims, ok := middleware.Claims(c); ok && claims != nil {
		email = claims.Email
		name = claims.Name
		if name == "" {
			name = email
		}
		role = models.RoleFromGroups(claims.Groups, claims.IsSuperuser)
		perms = claims.Permissions
	}
	spec, _ := models.Roles[role]
	return map[string]any{
		"email":       email,
		"name":        name,
		"role":        role,
		"role_label":  spec.Label,
		"role_full":   spec.Full,
		"pages":       spec.Pages,
		"modals":      spec.Modals,
		"permissions": perms,
	}
}

func (h *API) Bootstrap(c *gin.Context) {
	sess := h.sessionFromContext(c)
	pc := h.permissionContext(c)
	c.JSON(http.StatusOK, gin.H{
		"service":      h.Cfg.ServiceName,
		"api_prefix":   h.Cfg.GatewayAPIPrefix + "/v1",
		"public_api":   h.Cfg.PublicAPIURL,
		"session":      sess,
		"permissions":  pc,
		"page_titles":  models.PageTitles,
		"roles":        models.Roles,
		"sync_status":  "connected",
		"modules":      []string{"crm", "dms", "erp", "lims", "wms", "scm"},
	})
}

func (h *API) Session(c *gin.Context) {
	c.JSON(http.StatusOK, h.sessionFromContext(c))
}

func (h *API) PermissionsCatalog(c *gin.Context) {
	c.JSON(http.StatusOK, models.PermissionCatalogData())
}

func (h *API) Lookups(c *gin.Context) {
	items, err := h.Repo.Lookups(c.Request.Context(), c.Param("kind"))
	if err != nil {
		apierr.JSONStatus(c, http.StatusBadRequest, err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": items})
}

func genericList(c *gin.Context, fn func(ctx *gin.Context, opts store.ListOpts) ([]map[string]any, int, error)) {
	opts := scopedListOpts(c)
	items, total, err := fn(c, opts)
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "list failed")
		return
	}
	paginated(c, items, total)
}

func genericCreate(c *gin.Context, fn func(ctx *gin.Context, in map[string]any) (map[string]any, error)) {
	var in map[string]any
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	item, err := fn(c, in)
	if err != nil {
		writeFailed(c, err, "create failed")
		return
	}
	c.JSON(http.StatusCreated, item)
}

// writeFailed answers a failed marketing write with the status the cause
// deserves. These helpers used to answer every failure with a bare 500 — an
// unknown id, a missing required field and a value of the wrong type all read
// as a server fault, and a PATCH to a deleted record looked like an outage.
//
//   - pgx.ErrNoRows                 -> 404
//   - store.ErrInvalidInput         -> 400 with the store's message
//   - store.ErrConflict             -> 409 with the store's message
//   - 23502 not_null_violation      -> 400 "<column> is required"
//   - 23505 unique, 23514 check     -> 400 naming the constraint
//   - 23503 foreign_key_violation   -> 400 referenced record not found
//   - 22P02, 22007, 22008, 22003    -> 400 invalid value
//
// Anything else is logged and stays 500.
func writeFailed(c *gin.Context, err error, msg string) {
	if errors.Is(err, pgx.ErrNoRows) {
		notFound(c)
		return
	}
	if errors.Is(err, store.ErrInvalidInput) {
		badRequest(c, err.Error())
		return
	}
	if errors.Is(err, store.ErrConflict) {
		apierr.JSONStatus(c, http.StatusConflict, err.Error())
		return
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23502":
			badRequest(c, pgErr.ColumnName+" is required")
			return
		case "23505":
			badRequest(c, "duplicate value violates "+pgErr.ConstraintName)
			return
		case "23514":
			badRequest(c, "value violates "+pgErr.ConstraintName)
			return
		case "23503":
			badRequest(c, "referenced record not found")
			return
		case "22P02", "22007", "22008", "22003":
			badRequest(c, "invalid value: "+pgErr.Message)
			return
		}
	}
	slog.Error("marketing write failed", "path", c.FullPath(), "err", err)
	apierr.JSONStatus(c, http.StatusInternalServerError, msg)
}

// validRecordID reports whether id can name a row. Every marketing register's
// id is a uuid (0011_uuid_entity_ids.sql), so anything else is an unknown id:
// answered 404 rather than reaching Postgres as an invalid uuid literal.
func validRecordID(id string) bool {
	_, err := uuid.Parse(id)
	return err == nil
}

func (h *API) MarketingHub(c *gin.Context) {
	summary, _ := h.Repo.MarketingHubSummary(c.Request.Context())
	c.JSON(http.StatusOK, summary)
}

func (h *API) ListSegments(c *gin.Context) {
	genericList(c, func(ctx *gin.Context, opts store.ListOpts) ([]map[string]any, int, error) {
		return h.Repo.ListSegments(ctx.Request.Context(), opts)
	})
}

func (h *API) CreateSegment(c *gin.Context) {
	genericCreate(c, func(ctx *gin.Context, in map[string]any) (map[string]any, error) {
		return h.Repo.CreateSegment(ctx.Request.Context(), in)
	})
}

func (h *API) ListJourneys(c *gin.Context) {
	genericList(c, func(ctx *gin.Context, opts store.ListOpts) ([]map[string]any, int, error) {
		return h.Repo.ListJourneys(ctx.Request.Context(), opts)
	})
}

func (h *API) CreateJourney(c *gin.Context) {
	genericCreate(c, func(ctx *gin.Context, in map[string]any) (map[string]any, error) {
		return h.Repo.CreateJourney(ctx.Request.Context(), in)
	})
}

func (h *API) ListPersonas(c *gin.Context) {
	genericList(c, func(ctx *gin.Context, opts store.ListOpts) ([]map[string]any, int, error) {
		return h.Repo.ListPersonas(ctx.Request.Context(), opts)
	})
}

func (h *API) CreatePersona(c *gin.Context) {
	genericCreate(c, func(ctx *gin.Context, in map[string]any) (map[string]any, error) {
		return h.Repo.CreatePersona(ctx.Request.Context(), in)
	})
}

func (h *API) ListEvents(c *gin.Context) {
	genericList(c, func(ctx *gin.Context, opts store.ListOpts) ([]map[string]any, int, error) {
		return h.Repo.ListEvents(ctx.Request.Context(), opts)
	})
}

func (h *API) CreateEvent(c *gin.Context) {
	genericCreate(c, func(ctx *gin.Context, in map[string]any) (map[string]any, error) {
		return h.Repo.CreateEvent(ctx.Request.Context(), in)
	})
}

func (h *API) ListContentAssets(c *gin.Context) {
	genericList(c, func(ctx *gin.Context, opts store.ListOpts) ([]map[string]any, int, error) {
		return h.Repo.ListContentAssets(ctx.Request.Context(), opts)
	})
}

func (h *API) CreateContentAsset(c *gin.Context) {
	genericCreate(c, func(ctx *gin.Context, in map[string]any) (map[string]any, error) {
		return h.Repo.CreateContentAsset(ctx.Request.Context(), in)
	})
}

func (h *API) ListEmailSends(c *gin.Context) {
	genericList(c, func(ctx *gin.Context, opts store.ListOpts) ([]map[string]any, int, error) {
		return h.Repo.ListEmailSends(ctx.Request.Context(), opts)
	})
}

func (h *API) CreateEmailSend(c *gin.Context) {
	genericCreate(c, func(ctx *gin.Context, in map[string]any) (map[string]any, error) {
		return h.Repo.CreateEmailSend(ctx.Request.Context(), in)
	})
}

func (h *API) ListSocialPosts(c *gin.Context) {
	genericList(c, func(ctx *gin.Context, opts store.ListOpts) ([]map[string]any, int, error) {
		return h.Repo.ListSocialPosts(ctx.Request.Context(), opts)
	})
}

func (h *API) CreateSocialPost(c *gin.Context) {
	genericCreate(c, func(ctx *gin.Context, in map[string]any) (map[string]any, error) {
		return h.Repo.CreateSocialPost(ctx.Request.Context(), in)
	})
}

func (h *API) ListSEOKeywords(c *gin.Context) {
	genericList(c, func(ctx *gin.Context, opts store.ListOpts) ([]map[string]any, int, error) {
		return h.Repo.ListSEOKeywords(ctx.Request.Context(), opts)
	})
}

func (h *API) CreateSEOKeyword(c *gin.Context) {
	genericCreate(c, func(ctx *gin.Context, in map[string]any) (map[string]any, error) {
		return h.Repo.CreateSEOKeyword(ctx.Request.Context(), in)
	})
}

func (h *API) ListBudgetPlans(c *gin.Context) {
	genericList(c, func(ctx *gin.Context, opts store.ListOpts) ([]map[string]any, int, error) {
		return h.Repo.ListBudgetPlans(ctx.Request.Context(), opts)
	})
}

func (h *API) CreateBudgetPlan(c *gin.Context) {
	genericCreate(c, func(ctx *gin.Context, in map[string]any) (map[string]any, error) {
		return h.Repo.CreateBudgetPlan(ctx.Request.Context(), in)
	})
}

func (h *API) ListMQLs(c *gin.Context) {
	genericList(c, func(ctx *gin.Context, opts store.ListOpts) ([]map[string]any, int, error) {
		return h.Repo.ListMQLs(ctx.Request.Context(), opts)
	})
}

func (h *API) GetBrandKit(c *gin.Context) {
	kit, err := h.Repo.GetBrandKit(c.Request.Context())
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "brand kit failed")
		return
	}
	c.JSON(http.StatusOK, kit)
}

func (h *API) DemandGenMetrics(c *gin.Context) {
	m, err := h.Repo.DemandGenMetrics(c.Request.Context())
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "demand gen metrics failed")
		return
	}
	c.JSON(http.StatusOK, m)
}

func (h *API) BridgeStreams(c *gin.Context) {
	streams, err := h.Repo.ListBridgeStreams(c.Request.Context())
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "streams failed")
		return
	}
	c.JSON(http.StatusOK, gin.H{"streams": streams})
}

func (h *API) BridgePendingImports(c *gin.Context) {
	items, total, err := h.Repo.ListPendingImports(c.Request.Context())
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "imports failed")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": items, "meta": gin.H{"total": total}})
}

func (h *API) BridgeFieldMappings(c *gin.Context) {
	items, err := h.Repo.ListFieldMappings(c.Request.Context())
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "mappings failed")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": items})
}

func (h *API) BridgeSyncLog(c *gin.Context) {
	items, err := h.Repo.ListSyncLog(c.Request.Context(), 50)
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "sync log failed")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": items})
}

func (h *API) ListOutlets(c *gin.Context) {
	genericList(c, func(ctx *gin.Context, opts store.ListOpts) ([]map[string]any, int, error) {
		return h.Repo.ListOutlets(ctx.Request.Context(), opts)
	})
}

func (h *API) GetOutlet(c *gin.Context) {
	item, err := h.Repo.GetOutlet(c.Request.Context(), c.Param("id"))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "get outlet failed")
		return
	}
	c.JSON(http.StatusOK, item)
}

func (h *API) GetOutlet360(c *gin.Context) {
	item, err := h.Repo.GetOutlet360(c.Request.Context(), c.Param("id"))
	if err != nil {
		notFound(c)
		return
	}
	c.JSON(http.StatusOK, item)
}

func (h *API) ListExportCustomers(c *gin.Context) {
	genericList(c, func(ctx *gin.Context, opts store.ListOpts) ([]map[string]any, int, error) {
		return h.Repo.ListExportCustomers(ctx.Request.Context(), opts)
	})
}

func (h *API) CreateExportCustomer(c *gin.Context) {
	genericCreate(c, func(ctx *gin.Context, in map[string]any) (map[string]any, error) {
		return h.Repo.CreateExportCustomer(ctx.Request.Context(), in)
	})
}

func (h *API) ListLoyaltyTiers(c *gin.Context) {
	items, err := h.Repo.ListLoyaltyTiers(c.Request.Context())
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "tiers failed")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": items})
}

func (h *API) ListLoyaltyOutlets(c *gin.Context) {
	genericList(c, func(ctx *gin.Context, opts store.ListOpts) ([]map[string]any, int, error) {
		return h.Repo.ListLoyaltyOutlets(ctx.Request.Context(), opts)
	})
}

func (h *API) CreateLoyaltyPromotion(c *gin.Context) {
	genericCreate(c, func(ctx *gin.Context, in map[string]any) (map[string]any, error) {
		return h.Repo.CreateLoyaltyPromotion(ctx.Request.Context(), in)
	})
}

func (h *API) InsightsSummary(c *gin.Context) {
	s, err := h.Repo.InsightsSummary(c.Request.Context())
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "insights summary failed")
		return
	}
	c.JSON(http.StatusOK, s)
}

func (h *API) AISuggestions(c *gin.Context) {
	items, err := h.Repo.AISuggestions(c.Request.Context(), viewerScope(c))
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "ai suggestions failed")
		return
	}
	c.JSON(http.StatusOK, gin.H{"suggestions": items})
}

func (h *API) AICopilotChat(c *gin.Context) {
	var in struct {
		Message string `json:"message"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	in.Message = strings.TrimSpace(in.Message)
	if in.Message == "" {
		badRequest(c, "message is required")
		return
	}

	suggestions, _ := h.Repo.AISuggestions(c.Request.Context(), viewerScope(c))
	actions := []map[string]any{}
	for _, s := range suggestions {
		if id, ok := s["deal_id"].(string); ok {
			actions = append(actions, map[string]any{"label": s["title"], "page": "deals", "id": id})
		}
	}
	if len(actions) == 0 {
		actions = append(actions, map[string]any{"label": "Open pipeline", "page": "deals"})
	}

	// Deterministic fallback used when the shared AI platform is not configured
	// or the call fails, so the copilot always returns something useful.
	reply := "Review your top negotiation-stage deals for follow-ups this week."
	if h.AI != nil && h.AI.Enabled() {
		if answer, err := h.AI.Complete(c.Request.Context(), copilotSystemPrompt(suggestions), in.Message, 512); err != nil {
			slog.Warn("ai copilot completion failed; using fallback reply", "err", err)
		} else if answer != "" {
			reply = answer
		}
	}
	c.JSON(http.StatusOK, gin.H{"reply": reply, "actions": actions})
}

// copilotSystemPrompt grounds the model in the caller's live CRM context so the
// reply references real pipeline data rather than generic advice.
func copilotSystemPrompt(suggestions []map[string]any) string {
	var b strings.Builder
	b.WriteString("You are the IAG CRM sales copilot. Answer concisely (2-4 sentences) and be action-oriented for a B2B sales team. ")
	if len(suggestions) > 0 {
		b.WriteString("Current pipeline signals you may reference:\n")
		for i, s := range suggestions {
			if i >= 8 {
				break
			}
			title, _ := s["title"].(string)
			if title != "" {
				b.WriteString("- " + title + "\n")
			}
		}
	}
	return b.String()
}

func genericGet(c *gin.Context, fn func(ctx *gin.Context, id string) (map[string]any, error)) {
	if !validRecordID(c.Param("id")) {
		notFound(c)
		return
	}
	item, err := fn(c, c.Param("id"))
	if err != nil {
		writeFailed(c, err, "get failed")
		return
	}
	c.JSON(http.StatusOK, item)
}

func genericPatch(c *gin.Context, fn func(ctx *gin.Context, id string, patch map[string]any) (map[string]any, error)) {
	if !validRecordID(c.Param("id")) {
		notFound(c)
		return
	}
	var patch map[string]any
	if err := c.ShouldBindJSON(&patch); err != nil {
		badRequest(c, "invalid body")
		return
	}
	item, err := fn(c, c.Param("id"), patch)
	if err != nil {
		writeFailed(c, err, "update failed")
		return
	}
	c.JSON(http.StatusOK, item)
}

func genericDelete(c *gin.Context, fn func(ctx *gin.Context, id string) error) {
	if !validRecordID(c.Param("id")) {
		notFound(c)
		return
	}
	if err := fn(c, c.Param("id")); err != nil {
		writeFailed(c, err, "delete failed")
		return
	}
	c.Status(http.StatusNoContent)
}

func (h *API) GetSegment(c *gin.Context) {
	genericGet(c, func(ctx *gin.Context, id string) (map[string]any, error) {
		return h.Repo.GetGenericRow(ctx.Request.Context(), "crm_segments", "name, kind, refresh, rules, member_count", id)
	})
}
func (h *API) PatchSegment(c *gin.Context) {
	genericPatch(c, func(ctx *gin.Context, id string, patch map[string]any) (map[string]any, error) {
		return h.Repo.PatchRow(ctx.Request.Context(), "crm_segments", id, patch, []store.PatchField{
			{Key: "name", Col: "name", Kind: store.FieldText},
			{Key: "kind", Col: "kind", Kind: store.FieldText},
			{Key: "refresh", Col: "refresh", Kind: store.FieldText},
			{Key: "rules", Col: "rules", Kind: store.FieldText},
		}, "name, kind, refresh, rules, member_count")
	})
}
func (h *API) DeleteSegment(c *gin.Context) {
	genericDelete(c, func(ctx *gin.Context, id string) error {
		return h.Repo.DeleteGenericRow(ctx.Request.Context(), "crm_segments", id)
	})
}

func (h *API) GetJourney(c *gin.Context) {
	genericGet(c, func(ctx *gin.Context, id string) (map[string]any, error) {
		return h.Repo.GetGenericRow(ctx.Request.Context(), "crm_journeys", "name, trigger, template, goal, status, enrolled, conversion", id)
	})
}
func (h *API) PatchJourney(c *gin.Context) {
	genericPatch(c, func(ctx *gin.Context, id string, patch map[string]any) (map[string]any, error) {
		return h.Repo.PatchRow(ctx.Request.Context(), "crm_journeys", id, patch, []store.PatchField{
			{Key: "name", Col: "name", Kind: store.FieldText},
			{Key: "trigger", Col: "trigger", Kind: store.FieldText},
			{Key: "template", Col: "template", Kind: store.FieldText},
			{Key: "goal", Col: "goal", Kind: store.FieldText},
			{Key: "status", Col: "status", Kind: store.FieldText},
		}, "name, trigger, template, goal, status, enrolled, conversion")
	})
}
func (h *API) DeleteJourney(c *gin.Context) {
	genericDelete(c, func(ctx *gin.Context, id string) error {
		return h.Repo.DeleteGenericRow(ctx.Request.Context(), "crm_journeys", id)
	})
}

func (h *API) GetPersona(c *gin.Context) {
	genericGet(c, func(ctx *gin.Context, id string) (map[string]any, error) {
		return h.Repo.GetGenericRow(ctx.Request.Context(), "crm_personas", "name, buyer_role, region, seniority, content_tags, story", id)
	})
}
func (h *API) PatchPersona(c *gin.Context) {
	genericPatch(c, func(ctx *gin.Context, id string, patch map[string]any) (map[string]any, error) {
		// seniority and content_tags are read by create but were ignored by PATCH.
		// content_tags is a TEXT column (comma separated); an array of strings is
		// accepted and joined.
		return h.Repo.PatchRow(ctx.Request.Context(), "crm_personas", id, patch, []store.PatchField{
			{Key: "name", Col: "name", Kind: store.FieldText},
			{Key: "buyer_role", Col: "buyer_role", Kind: store.FieldText},
			{Key: "region", Col: "region", Kind: store.FieldText},
			{Key: "seniority", Col: "seniority", Kind: store.FieldText},
			{Key: "content_tags", Col: "content_tags", Kind: store.FieldTags},
			{Key: "story", Col: "story", Kind: store.FieldText},
		}, "name, buyer_role, region, seniority, content_tags, story")
	})
}
func (h *API) DeletePersona(c *gin.Context) {
	genericDelete(c, func(ctx *gin.Context, id string) error {
		return h.Repo.DeleteGenericRow(ctx.Request.Context(), "crm_personas", id)
	})
}

func (h *API) GetMarketingEvent(c *gin.Context) {
	genericGet(c, func(ctx *gin.Context, id string) (map[string]any, error) {
		return h.Repo.GetGenericRow(ctx.Request.Context(), "crm_events", "name, event_type, city, starts_on, ends_on, budget_usd, mql_target, registrations, status", id)
	})
}
func (h *API) PatchMarketingEvent(c *gin.Context) {
	genericPatch(c, func(ctx *gin.Context, id string, patch map[string]any) (map[string]any, error) {
		// budget_usd and mql_target are read by create but were ignored by PATCH;
		// starts_on/ends_on were read by neither, so an event's dates could not be set.
		return h.Repo.PatchRow(ctx.Request.Context(), "crm_events", id, patch, []store.PatchField{
			{Key: "name", Col: "name", Kind: store.FieldText},
			{Key: "type", Col: "event_type", Kind: store.FieldText},
			{Key: "city", Col: "city", Kind: store.FieldText},
			{Key: "status", Col: "status", Kind: store.FieldText},
			{Key: "budget_usd", Col: "budget_usd", Kind: store.FieldNum},
			{Key: "mql_target", Col: "mql_target", Kind: store.FieldInt},
			{Key: "starts_on", Col: "starts_on", Kind: store.FieldDate},
			{Key: "ends_on", Col: "ends_on", Kind: store.FieldDate},
		}, "name, event_type, city, starts_on, ends_on, budget_usd, mql_target, registrations, status")
	})
}
func (h *API) DeleteMarketingEvent(c *gin.Context) {
	genericDelete(c, func(ctx *gin.Context, id string) error {
		return h.Repo.DeleteGenericRow(ctx.Request.Context(), "crm_events", id)
	})
}

func (h *API) GetContentAsset(c *gin.Context) {
	genericGet(c, func(ctx *gin.Context, id string) (map[string]any, error) {
		return h.Repo.GetGenericRow(ctx.Request.Context(), "crm_content_assets", "name, asset_type, format, tags, status, usage_count", id)
	})
}
func (h *API) PatchContentAsset(c *gin.Context) {
	genericPatch(c, func(ctx *gin.Context, id string, patch map[string]any) (map[string]any, error) {
		return h.Repo.PatchRow(ctx.Request.Context(), "crm_content_assets", id, patch, []store.PatchField{
			{Key: "name", Col: "name", Kind: store.FieldText},
			{Key: "type", Col: "asset_type", Kind: store.FieldText},
			{Key: "format", Col: "format", Kind: store.FieldText},
			{Key: "tags", Col: "tags", Kind: store.FieldTags},
			{Key: "status", Col: "status", Kind: store.FieldText},
		}, "name, asset_type, format, tags, status, usage_count")
	})
}
func (h *API) DeleteContentAsset(c *gin.Context) {
	genericDelete(c, func(ctx *gin.Context, id string) error {
		return h.Repo.DeleteGenericRow(ctx.Request.Context(), "crm_content_assets", id)
	})
}

func (h *API) GetEmailSend(c *gin.Context) {
	genericGet(c, func(ctx *gin.Context, id string) (map[string]any, error) {
		return h.Repo.GetGenericRow(ctx.Request.Context(), "crm_email_sends", "subject, template, status, scheduled_at, open_rate", id)
	})
}
func (h *API) PatchEmailSend(c *gin.Context) {
	genericPatch(c, func(ctx *gin.Context, id string, patch map[string]any) (map[string]any, error) {
		return h.Repo.PatchRow(ctx.Request.Context(), "crm_email_sends", id, patch, []store.PatchField{
			{Key: "subject", Col: "subject", Kind: store.FieldText},
			{Key: "template", Col: "template", Kind: store.FieldText},
			{Key: "status", Col: "status", Kind: store.FieldText},
			{Key: "body", Col: "body", Kind: store.FieldText},
		}, "subject, template, status, scheduled_at, open_rate")
	})
}
func (h *API) DeleteEmailSend(c *gin.Context) {
	genericDelete(c, func(ctx *gin.Context, id string) error {
		return h.Repo.DeleteGenericRow(ctx.Request.Context(), "crm_email_sends", id)
	})
}

func (h *API) GetSocialPost(c *gin.Context) {
	item, err := h.Repo.GetSocialPost(c.Request.Context(), c.Param("id"))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "get social post failed")
		return
	}
	c.JSON(http.StatusOK, item)
}
func (h *API) PatchSocialPost(c *gin.Context) {
	genericPatch(c, func(ctx *gin.Context, id string, patch map[string]any) (map[string]any, error) {
		coerceSocialPatch(patch)
		if _, err := h.Repo.PatchRow(ctx.Request.Context(), "crm_social_posts", id, patch, []store.PatchField{
			{Key: "platforms", Col: "platforms", Kind: store.FieldText},
			{Key: "content", Col: "content", Kind: store.FieldText},
			{Key: "status", Col: "status", Kind: store.FieldText},
		}, "platforms, content, status, scheduled_at"); err != nil {
			return nil, err
		}
		return h.Repo.GetSocialPost(ctx.Request.Context(), id)
	})
}

func coerceSocialPatch(patch map[string]any) {
	if _, ok := patch["platforms"]; !ok {
		if v, ok := patch["network"].(string); ok && v != "" {
			patch["platforms"] = v
		} else if v, ok := patch["handle"].(string); ok && v != "" {
			patch["platforms"] = v
		}
	}
	if _, ok := patch["content"]; !ok {
		if v, ok := patch["message"].(string); ok {
			patch["content"] = v
		}
	}
}
func (h *API) DeleteSocialPost(c *gin.Context) {
	genericDelete(c, func(ctx *gin.Context, id string) error {
		return h.Repo.DeleteGenericRow(ctx.Request.Context(), "crm_social_posts", id)
	})
}

func (h *API) GetSEOKeyword(c *gin.Context) {
	genericGet(c, func(ctx *gin.Context, id string) (map[string]any, error) {
		return h.Repo.GetGenericRow(ctx.Request.Context(), "crm_seo_keywords", "term, intent, locale, landing_page, rank", id)
	})
}
func (h *API) PatchSEOKeyword(c *gin.Context) {
	genericPatch(c, func(ctx *gin.Context, id string, patch map[string]any) (map[string]any, error) {
		return h.Repo.PatchRow(ctx.Request.Context(), "crm_seo_keywords", id, patch, []store.PatchField{
			{Key: "term", Col: "term", Kind: store.FieldText},
			{Key: "intent", Col: "intent", Kind: store.FieldText},
			{Key: "locale", Col: "locale", Kind: store.FieldText},
			{Key: "landing_page", Col: "landing_page", Kind: store.FieldText},
		}, "term, intent, locale, landing_page, rank")
	})
}
func (h *API) DeleteSEOKeyword(c *gin.Context) {
	genericDelete(c, func(ctx *gin.Context, id string) error {
		return h.Repo.DeleteGenericRow(ctx.Request.Context(), "crm_seo_keywords", id)
	})
}

func (h *API) GetBudgetPlan(c *gin.Context) {
	genericGet(c, func(ctx *gin.Context, id string) (map[string]any, error) {
		return h.Repo.GetGenericRow(ctx.Request.Context(), "crm_budget_plans", store.BudgetPlanCols, id)
	})
}
// PatchBudgetPlan: every create field is patchable (see store.PatchBudgetPlan
// for the published-plan rule and the channels merge).
func (h *API) PatchBudgetPlan(c *gin.Context) {
	genericPatch(c, func(ctx *gin.Context, id string, patch map[string]any) (map[string]any, error) {
		var item map[string]any
		err := h.Repo.WithinTx(ctx.Request.Context(), func(tx context.Context) error {
			var e error
			item, e = h.Repo.PatchBudgetPlan(tx, id, patch)
			return e
		})
		return item, err
	})
}
func (h *API) DeleteBudgetPlan(c *gin.Context) {
	genericDelete(c, func(ctx *gin.Context, id string) error {
		return h.Repo.DeleteGenericRow(ctx.Request.Context(), "crm_budget_plans", id)
	})
}

// PublishBudgetPlan emits crm.marketing_budget.published so finance can draft
// MKT cost-centre plan lines (still requires finance approve before procurement).
func (h *API) PublishBudgetPlan(c *gin.Context) {
	id := strings.TrimSpace(c.Param("id"))
	if id == "" {
		badRequest(c, "id required")
		return
	}
	if !validRecordID(id) {
		apierr.JSONStatus(c, http.StatusNotFound, "budget plan not found")
		return
	}
	row, err := h.Repo.GetGenericRow(c.Request.Context(), "crm_budget_plans", store.BudgetPlanCols, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			apierr.JSONStatus(c, http.StatusNotFound, "budget plan not found")
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "could not load budget plan")
		return
	}
	// Finance's consumer parses only the 2027-Q1 / Q1 2027 shapes and drops
	// anything else without telling anyone, so refuse here where it is seen.
	if q, _ := row["quarter"].(string); !store.ValidQuarter(q) {
		badRequest(c, "quarter must look like 2027-Q1 or Q1 2027 before the plan can be published")
		return
	}
	// A disabled bus accepts the event and drops it; answering "published"
	// (and stamping published_at) would record a publish that never happened.
	if !h.Events.Enabled() {
		apierr.JSONStatus(c, http.StatusServiceUnavailable, "event bus not configured")
		return
	}
	publishRef := uuid.NewString()
	payload := map[string]any{
		"budgetPlanId": id,
		"publishRef":   publishRef,
		"name":         row["name"],
		"quarter":      row["quarter"],
		"owner":        row["owner"],
		"channels":     row["channels"],
		"mqlTarget":    row["mql_target"],
		"sqlTarget":    row["sql_target"],
		"wonTarget":    row["won_target"],
	}
	// The event and the published_at stamp commit together (outbox), so the
	// plan never claims a publish that was not enqueued, nor the reverse.
	if err := h.Repo.WithinTx(c.Request.Context(), func(ctx context.Context) error {
		if err := h.Events.EnqueueCommercial(ctx, events.TypeMarketingBudgetPublished, payload, id); err != nil {
			return err
		}
		return h.Repo.MarkBudgetPlanPublished(ctx, id, publishRef)
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			apierr.JSONStatus(c, http.StatusNotFound, "budget plan not found")
			return
		}
		slog.Error("publish marketing budget", "id", id, "err", err)
		apierr.JSONStatus(c, http.StatusInternalServerError, "could not publish marketing budget")
		return
	}
	plan, _ := h.Repo.GetGenericRow(c.Request.Context(), "crm_budget_plans", store.BudgetPlanCols, id)
	c.JSON(http.StatusAccepted, gin.H{
		"published": true, "id": id, "event": events.TypeMarketingBudgetPublished,
		"publish_ref": publishRef, "plan": plan,
	})
}

func (h *API) GetSEOAuditJob(c *gin.Context) {
	job, err := h.Repo.GetSEOAuditJob(c.Request.Context(), c.Param("id"))
	if err != nil {
		notFound(c)
		return
	}
	c.JSON(http.StatusOK, job)
}

// GetDealForecast is a window, not the overview again. It used to return
// PipelineSummary under a second key — the same five numbers — so any client
// showing both presented one calculation twice and called one a forecast.
// `expected` is the probability-weighted value of open deals closing within
// ?days (default 90); `committed` is the unweighted value of those already at
// proposal or negotiation.
func (h *API) GetDealForecast(c *gin.Context) {
	days, _ := strconv.Atoi(c.DefaultQuery("days", "90"))
	if days <= 0 || days > 365 {
		days = 90
	}
	scope := viewerScope(c)
	forecast, err := h.Repo.DealForecast(c.Request.Context(), days, scope)
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "forecast failed")
		return
	}
	summary, _ := h.Repo.PipelineSummary(c.Request.Context(), scope)
	forecast["summary"] = summary
	c.JSON(http.StatusOK, forecast)
}

func (h *API) GetAccount360(c *gin.Context) {
	acct, err := h.Repo.GetAccount(c.Request.Context(), c.Param("id"))
	if err != nil {
		notFound(c)
		return
	}
	if !enforceOwner(c, acct.Owner) {
		return
	}
	scope := store.ListOpts{Limit: 20, AccountID: acct.ID}
	deals, _, _ := h.Repo.ListDeals(c.Request.Context(), scope)
	contacts, _, _ := h.Repo.ListContacts(c.Request.Context(), scope)
	tickets, _, _ := h.Repo.ListTickets(c.Request.Context(), scope)
	quotes, _, _ := h.Repo.ListQuotes(c.Request.Context(), scope)
	out := gin.H{
		"account":  acct,
		"deals":    deals,
		"contacts": contacts,
		"tickets":  tickets,
		"quotes":   quotes,
	}
	customerRef := acct.FinanceCustomerRef
	if customerRef == "" && acct.Name != "" {
		customerRef = acct.Name
	}
	if h.Finance != nil && h.Finance.Enabled() && customerRef != "" {
		if stmt, err := h.Finance.CustomerStatement(c.Request.Context(), customerRef); err == nil {
			out["finance"] = stmt
		}
	}
	c.JSON(http.StatusOK, out)
}
