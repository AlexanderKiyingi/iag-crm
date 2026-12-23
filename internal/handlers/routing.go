package handlers

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"

	"github.com/alvor-technologies/iag-platform-go/apierr"
	"github.com/iag/crm/backend/internal/store"
)

// PermRoutingManage gates every territory and assignment-rule write. It is
// granted to crm-administrator and crm-sales-manager only.
const PermRoutingManage = "routing.manage"

// routingWriteErr maps store errors for the territory and rule writes. An
// unknown id (malformed ids included: the columns are text) is a 404.
func routingWriteErr(c *gin.Context, err error, fallback string) {
	if errors.Is(err, pgx.ErrNoRows) {
		notFound(c)
		return
	}
	apierr.JSONStatus(c, http.StatusInternalServerError, fallback)
}

// blankWhenSet reports whether a sparse field was sent but is blank, which the
// create validation would refuse for a required field.
func blankWhenSet(v *string) bool {
	return v != nil && strings.TrimSpace(*v) == ""
}

func (h *API) ListTerritories(c *gin.Context) {
	items, err := h.Repo.ListTerritories(c.Request.Context())
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "list territories failed")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": items})
}

func (h *API) CreateTerritory(c *gin.Context) {
	var in struct {
		Name       string `json:"name"`
		Region     string `json:"region"`
		OwnerEmail string `json:"owner_email"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || strings.TrimSpace(in.Name) == "" || strings.TrimSpace(in.OwnerEmail) == "" {
		badRequest(c, "name and owner_email are required")
		return
	}
	item, err := h.Repo.CreateTerritory(c.Request.Context(), in.Name, in.Region, in.OwnerEmail)
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "create territory failed")
		return
	}
	h.recordAudit(c, "TerritoryCreated", store.AuditDetail("territory", item.ID, "created"))
	c.JSON(http.StatusCreated, item)
}

// PatchTerritory is sparse: only the keys sent change. name and owner_email,
// required at create, may not be set blank.
func (h *API) PatchTerritory(c *gin.Context) {
	var in struct {
		Name       *string `json:"name"`
		Region     *string `json:"region"`
		OwnerEmail *string `json:"owner_email"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	if blankWhenSet(in.Name) || blankWhenSet(in.OwnerEmail) {
		badRequest(c, "name and owner_email are required")
		return
	}
	item, err := h.Repo.PatchTerritory(c.Request.Context(), c.Param("id"), store.TerritoryPatch{
		Name: in.Name, Region: in.Region, OwnerEmail: in.OwnerEmail,
	})
	if err != nil {
		routingWriteErr(c, err, "update territory failed")
		return
	}
	h.recordAudit(c, "TerritoryUpdated", store.AuditDetail("territory", item.ID, "updated"))
	c.JSON(http.StatusOK, item)
}

// DeleteTerritory removes a territory. Leads and rules hold a region string,
// not a territory id, so nothing is blocked or rewritten; see
// store.DeleteTerritory.
func (h *API) DeleteTerritory(c *gin.Context) {
	id := c.Param("id")
	if err := h.Repo.DeleteTerritory(c.Request.Context(), id); err != nil {
		routingWriteErr(c, err, "delete territory failed")
		return
	}
	h.recordAudit(c, "TerritoryDeleted", store.AuditDetail("territory", id, "deleted"))
	c.Status(http.StatusNoContent)
}

func (h *API) ListAssignmentRules(c *gin.Context) {
	items, err := h.Repo.ListAssignmentRules(c.Request.Context())
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "list assignment rules failed")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": items})
}

func (h *API) CreateAssignmentRule(c *gin.Context) {
	var in store.AssignmentRule
	if err := c.ShouldBindJSON(&in); err != nil || strings.TrimSpace(in.Name) == "" || strings.TrimSpace(in.OwnerEmail) == "" {
		badRequest(c, "name and owner_email are required")
		return
	}
	in.Active = true
	item, err := h.Repo.CreateAssignmentRule(c.Request.Context(), in)
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "create assignment rule failed")
		return
	}
	h.recordAudit(c, "AssignmentRuleCreated", store.AuditDetail("assignment_rule", item.ID, "created"))
	c.JSON(http.StatusCreated, item)
}

// PatchAssignmentRule is sparse: only the keys sent change. It takes the
// create fields plus active (false parks a rule without deleting it). name
// and owner_email may not be set blank; priority 0 means the default, 100,
// as at create.
func (h *API) PatchAssignmentRule(c *gin.Context) {
	var in struct {
		Name       *string `json:"name"`
		Region     *string `json:"region"`
		Segment    *string `json:"segment"`
		MinScore   *int    `json:"min_score"`
		OwnerEmail *string `json:"owner_email"`
		Priority   *int    `json:"priority"`
		Active     *bool   `json:"active"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	if blankWhenSet(in.Name) || blankWhenSet(in.OwnerEmail) {
		badRequest(c, "name and owner_email are required")
		return
	}
	if in.Priority != nil && *in.Priority == 0 {
		def := 100
		in.Priority = &def
	}
	item, err := h.Repo.PatchAssignmentRule(c.Request.Context(), c.Param("id"), store.AssignmentRulePatch{
		Name: in.Name, Region: in.Region, Segment: in.Segment, MinScore: in.MinScore,
		OwnerEmail: in.OwnerEmail, Priority: in.Priority, Active: in.Active,
	})
	if err != nil {
		routingWriteErr(c, err, "update assignment rule failed")
		return
	}
	h.recordAudit(c, "AssignmentRuleUpdated", store.AuditDetail("assignment_rule", item.ID, "updated"))
	c.JSON(http.StatusOK, item)
}

// DeleteAssignmentRule removes a rule; the next lead created no longer
// matches it.
func (h *API) DeleteAssignmentRule(c *gin.Context) {
	id := c.Param("id")
	if err := h.Repo.DeleteAssignmentRule(c.Request.Context(), id); err != nil {
		routingWriteErr(c, err, "delete assignment rule failed")
		return
	}
	h.recordAudit(c, "AssignmentRuleDeleted", store.AuditDetail("assignment_rule", id, "deleted"))
	c.Status(http.StatusNoContent)
}

func (h *API) ScoreLead(c *gin.Context) {
	id := c.Param("id")
	lead, err := h.Repo.GetLead(c.Request.Context(), id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "get lead failed")
		return
	}
	if !enforceOwner(c, lead.Owner) {
		return
	}

	score := lead.Score
	usedAI := false
	if h.AI != nil && h.AI.Enabled() {
		reply, aiErr := h.AI.Complete(
			c.Request.Context(),
			"You score B2B sales leads from 0 to 100. Reply with only an integer.",
			"Lead name: "+lead.Name+"\nCompany: "+lead.Company+"\nSource: "+lead.Source+
				"\nSegment: "+lead.Segment+"\nRegion: "+lead.Region+"\nNotes: "+lead.Notes+"\nCurrent score: "+strconv.Itoa(lead.Score),
			64,
		)
		if aiErr == nil {
			digits := strings.TrimSpace(reply)
			for _, part := range strings.FieldsFunc(digits, func(r rune) bool {
				return r < '0' || r > '9'
			}) {
				if n, err := strconv.Atoi(part); err == nil {
					score = n
					usedAI = true
					break
				}
			}
		}
	}
	if !usedAI {
		// Deterministic heuristic when AI platform is offline.
		score = 20
		if lead.Email != "" {
			score += 15
		}
		if lead.Company != "" {
			score += 15
		}
		if lead.Phone != "" {
			score += 10
		}
		if lead.Segment != "" {
			score += 10
		}
		if lead.Region != "" {
			score += 10
		}
		if lead.EstimatedValue != nil && *lead.EstimatedValue > 0 {
			score += 20
		}
		if score > 100 {
			score = 100
		}
	}

	item, err := h.Repo.SetLeadScore(c.Request.Context(), id, score)
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "score lead failed")
		return
	}
	method := "heuristic"
	if usedAI {
		method = "ai"
	}
	h.recordAudit(c, "LeadScored", store.AuditDetail("lead", item.ID, "score="+strconv.Itoa(item.Score)+";method="+method))
	c.JSON(http.StatusOK, gin.H{
		"id":           item.ID,
		"score":        item.Score,
		"score_method": method,
		"name":         item.Name,
		"company":      item.Company,
		"email":        item.Email,
		"status":       item.Status,
		"owner":        item.Owner,
		"updated_at":   item.UpdatedAt,
	})
}
