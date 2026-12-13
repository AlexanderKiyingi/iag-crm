package handlers

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/alvor-technologies/iag-platform-go/apierr"
	"github.com/iag/crm/backend/internal/store"
)

// deleteFailed answers a failed delete. An unknown or malformed id is 404; a
// row other records still point at is 409 with a message the user can act
// on — before this, every one of those was a bare 500.
//
//	{"error":{"code":"CONFLICT","message":"This customer still has 3 contacts and 1 quote; move or delete them first"},
//	 "references":{"contacts":3,"quotes":1}}
func deleteFailed(c *gin.Context, err error, fallback string) {
	var ref *store.ReferencedError
	var pgErr *pgconn.PgError
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		notFound(c)
	case errors.As(err, &ref):
		apierr.JSONWith(c, http.StatusConflict, ref.Message, gin.H{"references": ref.Counts})
	case errors.Is(err, store.ErrConflict):
		apierr.JSONStatus(c, http.StatusConflict, err.Error())
	case errors.As(err, &pgErr) && pgErr.Code == "23503":
		// A foreign key the store did not check for ahead of the delete.
		apierr.JSONStatus(c, http.StatusConflict, "other records still refer to this one; move or delete them first")
	case errors.As(err, &pgErr) && pgErr.Code == "22P02":
		// Not a uuid, so no row can have it.
		notFound(c)
	default:
		apierr.JSONStatus(c, http.StatusInternalServerError, fallback)
	}
}
