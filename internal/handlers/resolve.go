package handlers

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"

	"github.com/alvor-technologies/iag-platform-go/apierr"
	"github.com/iag/crm/backend/internal/auth"
	"github.com/iag/crm/backend/internal/store"
)

// resolvePerm is the read permission each kind needs, the same one its own
// GET /<kind>/:id route requires.
var resolvePerm = map[string]string{
	"account":  "accounts.read",
	"contact":  "contacts.read",
	"lead":     "leads.read",
	"deal":     "deals.read",
	"activity": "activities.read",
	"quote":    "quotes.read",
	"case":     "tickets.read",
	"sequence": "journeys.read",
}

// ResolveRecord answers GET /v1/resolve/:kind/:number with {"id": ...}: the
// record a link's number (DEAL-0003, QT-0001) stands for, so addresses carry
// numbers instead of uuids. It applies the read permission and the per-rep
// check of opening the record: another rep's record is 404, like GET by id.
func (h *API) ResolveRecord(c *gin.Context) {
	kind := c.Param("kind")
	perm, ok := resolvePerm[kind]
	if !ok {
		notFound(c)
		return
	}
	if !auth.HasPerm(c, perm) {
		apierr.Forbidden(c, "permission denied: "+perm)
		return
	}
	id, owner, err := h.Repo.ResolveRecord(c.Request.Context(), kind, c.Param("number"))
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, store.ErrUnknownKind) {
		notFound(c)
		return
	}
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "resolve failed")
		return
	}
	if !enforceOwner(c, owner) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"id": id})
}
