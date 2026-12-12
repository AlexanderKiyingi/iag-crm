package handlers

import (
	"context"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/alvor-technologies/iag-platform-go/apierr"

	"github.com/iag/crm/backend/internal/auth"
	"github.com/iag/crm/backend/internal/events"
	"github.com/iag/crm/backend/internal/store"
)

// ListAccountDuplicates serves GET /v1/accounts/duplicates: candidate customer
// groups (shared normalised name, email or phone). A sales rep only sees
// groups within their own book.
func (h *API) ListAccountDuplicates(c *gin.Context) {
	groups, err := h.Repo.FindAccountDuplicates(c.Request.Context(), viewerScope(c))
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "find duplicate accounts failed")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": groups, "meta": gin.H{"total": len(groups)}})
}

// ListContactDuplicates serves GET /v1/contacts/duplicates.
func (h *API) ListContactDuplicates(c *gin.Context) {
	groups, err := h.Repo.FindContactDuplicates(c.Request.Context(), viewerScope(c))
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "find duplicate contacts failed")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": groups, "meta": gin.H{"total": len(groups)}})
}

type mergeBody struct {
	FromIDs []string `json:"from_ids"`
}

// MergeAccounts serves POST /v1/accounts/:id/merge {"from_ids": [...]}.
func (h *API) MergeAccounts(c *gin.Context) {
	h.merge(c, "account", events.TypeAccountMerged, h.Repo.MergeAccounts)
}

// MergeContacts serves POST /v1/contacts/:id/merge {"from_ids": [...]}.
func (h *API) MergeContacts(c *gin.Context) {
	h.merge(c, "contact", events.TypeContactMerged, h.Repo.MergeContacts)
}

func (h *API) merge(c *gin.Context, entity, eventType string, run func(context.Context, store.MergeInput) (store.MergeResult, error)) {
	var body mergeBody
	if err := c.ShouldBindJSON(&body); err != nil {
		badRequest(c, "body must be {\"from_ids\": [...]}")
		return
	}
	ctx := c.Request.Context()
	// Old prefixed codes (ACC-0500) are accepted in the body as they are in
	// the path, where middleware.ResolveLegacyID already rewrote :id.
	from := make([]string, 0, len(body.FromIDs))
	for _, id := range body.FromIDs {
		from = append(from, h.Repo.ResolveLegacyID(ctx, id))
	}
	in := store.MergeInput{
		SurvivorID: c.Param("id"),
		FromIDs:    from,
		ScopeOwner: viewerScope(c),
		Actor:      auth.ActorName(c),
	}
	var res store.MergeResult
	err := h.Repo.WithinTx(ctx, func(ctx context.Context) error {
		var e error
		if res, e = run(ctx, in); e != nil {
			return e
		}
		if h.Events != nil {
			return h.Events.EnqueueCommercial(ctx, eventType, map[string]any{
				"survivor_id": res.SurvivorID, "merged_ids": res.MergedIDs,
			}, res.SurvivorID)
		}
		return nil
	})
	switch {
	case err == nil:
		c.JSON(http.StatusOK, res)
	case errors.Is(err, store.ErrNotFound):
		apierr.JSONStatus(c, http.StatusNotFound, entity+" not found: "+trimSentinel(err, store.ErrNotFound))
	case errors.Is(err, store.ErrInvalidInput):
		badRequest(c, err.Error())
	default:
		apierr.JSONStatus(c, http.StatusInternalServerError, "merge "+entity+"s failed")
	}
}

// trimSentinel drops the "not found: " prefix a wrapped sentinel adds.
func trimSentinel(err, sentinel error) string {
	msg, prefix := err.Error(), sentinel.Error()+": "
	if len(msg) > len(prefix) && msg[:len(prefix)] == prefix {
		return msg[len(prefix):]
	}
	return msg
}
