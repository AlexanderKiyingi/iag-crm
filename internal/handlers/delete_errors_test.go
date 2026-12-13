package handlers

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/iag/crm/backend/internal/store"
)

func TestDeleteFailedStatusCodes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, c := range []struct {
		name string
		err  error
		want int
	}{
		{"no rows", pgx.ErrNoRows, http.StatusNotFound},
		{"wrapped no rows", fmt.Errorf("delete: %w", pgx.ErrNoRows), http.StatusNotFound},
		{"referenced", &store.ReferencedError{Message: "still used", Counts: map[string]int{"contacts": 1}}, http.StatusConflict},
		{"conflict", fmt.Errorf("%w: busy", store.ErrConflict), http.StatusConflict},
		{"fk violation", &pgconn.PgError{Code: "23503"}, http.StatusConflict},
		{"malformed id", &pgconn.PgError{Code: "22P02"}, http.StatusNotFound},
		{"anything else", errors.New("boom"), http.StatusInternalServerError},
	} {
		w := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(w)
		deleteFailed(ctx, c.err, "delete failed")
		if w.Code != c.want {
			t.Errorf("%s: got %d, want %d (%s)", c.name, w.Code, c.want, w.Body.String())
		}
	}
}
