package router

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/iag/crm/backend/internal/ctxkeys"
	"github.com/iag/crm/backend/internal/handlers"
	"github.com/iag/crm/backend/internal/platformauth"
)

// /accounts/duplicates must reach its own handler, not GetAccount with
// id="duplicates", and a merge must demand both update and delete.
func TestDedupeRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	build := func(perms []string, seen *string) *gin.Engine {
		r := gin.New()
		v1 := r.Group("/v1")
		v1.Use(func(c *gin.Context) {
			c.Set(ctxkeys.Claims, &platformauth.Claims{Email: "u@iag.com", Permissions: perms})
			if seen != nil {
				*seen = c.FullPath()
				c.AbortWithStatus(http.StatusTeapot)
			}
		})
		registerSalesRoutes(v1, &handlers.API{})
		return r
	}

	for path, want := range map[string]string{
		"/v1/accounts/duplicates": "/v1/accounts/duplicates",
		"/v1/contacts/duplicates": "/v1/contacts/duplicates",
		"/v1/accounts/abc":        "/v1/accounts/:id",
	} {
		var seen string
		w := httptest.NewRecorder()
		build(nil, &seen).ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if seen != want {
			t.Errorf("GET %s matched %q, want %q", path, seen, want)
		}
	}

	for _, tc := range []struct {
		path    string
		perms   []string
		missing string
	}{
		{"/v1/accounts/x/merge", []string{"accounts.update"}, "accounts.delete"},
		{"/v1/accounts/x/merge", []string{"accounts.delete"}, "accounts.update"},
		{"/v1/contacts/x/merge", []string{"contacts.update"}, "contacts.delete"},
	} {
		w := httptest.NewRecorder()
		build(tc.perms, nil).ServeHTTP(w, httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(`{"from_ids":[]}`)))
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), tc.missing) {
			t.Errorf("POST %s with %v: got %d %s, want 403 naming %s", tc.path, tc.perms, w.Code, w.Body.String(), tc.missing)
		}
	}
}
