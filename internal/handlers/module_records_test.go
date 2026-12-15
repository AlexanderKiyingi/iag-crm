package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	crmDB "github.com/iag/crm/backend/db"
	"github.com/iag/crm/backend/internal/ctxkeys"
	"github.com/iag/crm/backend/internal/migrate"
	"github.com/iag/crm/backend/internal/platformauth"
	"github.com/iag/crm/backend/internal/store"
)

func moduleRouter(api *API, email string, groups []string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(ctxkeys.Claims, &platformauth.Claims{Email: email, Groups: groups})
	})
	r.GET("/modules/:module/records", api.ModuleRecordsList)
	r.POST("/modules/:module/records", api.ModuleRecordCreate)
	r.GET("/modules/:module/records/:id", api.ModuleRecordGet)
	r.PATCH("/modules/:module/records/:id", api.ModuleRecordPatch)
	r.DELETE("/modules/:module/records/:id", api.ModuleRecordDelete)
	return r
}

func do(r *gin.Engine, method, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	return w
}

var (
	repGroups     = []string{"crm-sales-rep"}
	managerGroups = []string{"crm-sales-manager"}
)

// A rep may not change the price list or the custom field definitions; the
// refusal comes before any database access.
func TestRepCannotWriteSharedModules(t *testing.T) {
	r := moduleRouter(&API{}, "rep@iag.test", repGroups)
	for _, m := range []string{"products", "custom-fields"} {
		if w := do(r, http.MethodPost, "/modules/"+m+"/records", `{"name":"x"}`); w.Code != http.StatusForbidden {
			t.Errorf("POST %s: got %d, want 403", m, w.Code)
		}
		if w := do(r, http.MethodPatch, "/modules/"+m+"/records/00000000-0000-0000-0000-000000000001", `{"name":"x"}`); w.Code != http.StatusForbidden {
			t.Errorf("PATCH %s: got %d, want 403", m, w.Code)
		}
		if w := do(r, http.MethodDelete, "/modules/"+m+"/records/00000000-0000-0000-0000-000000000001", ``); w.Code != http.StatusForbidden {
			t.Errorf("DELETE %s: got %d, want 403", m, w.Code)
		}
	}
}

func TestModuleOwnerStamping(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := func(email string, groups []string) *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Set(ctxkeys.Claims, &platformauth.Claims{Email: email, Groups: groups})
		return c
	}
	cases := []struct {
		name, module, email string
		groups              []string
		in, want            string
	}{
		{"rep blank owner", "documents", "rep@iag.test", repGroups, "", "rep@iag.test"},
		{"rep cannot hand a row away", "documents", "rep@iag.test", repGroups, "other@iag.test", "rep@iag.test"},
		{"manager blank owner", "documents", "boss@iag.test", managerGroups, "", "boss@iag.test"},
		{"manager keeps an owner it sets", "documents", "boss@iag.test", managerGroups, "rep@iag.test", "rep@iag.test"},
		{"shared module untouched", "products", "boss@iag.test", managerGroups, "", ""},
	}
	for _, tc := range cases {
		owner := tc.in
		moduleOwner(ctx(tc.email, tc.groups), tc.module, &owner)
		if owner != tc.want {
			t.Errorf("%s: owner = %q, want %q", tc.name, owner, tc.want)
		}
	}
}

// End to end against Postgres: a manager's products are visible to a rep,
// a rep's documents are theirs alone, and a rep cannot touch another rep's.
func TestIntegration_ModuleRecordSharing(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	if _, err := migrate.Up(ctx, pool, crmDB.Migrations()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if _, err := pool.Exec(ctx, `TRUNCATE crm_module_records`); err != nil {
		t.Fatalf("clean: %v", err)
	}
	api := &API{Repo: store.New(pool)}
	manager := moduleRouter(api, "boss@iag.test", managerGroups)
	alice := moduleRouter(api, "alice@iag.test", repGroups)
	bob := moduleRouter(api, "bob@iag.test", repGroups)

	if w := do(manager, http.MethodPost, "/modules/products/records", `{"name":"Robusta FAQ","status":"active","values":{"price":9000}}`); w.Code != http.StatusCreated {
		t.Fatalf("manager create product: %d %s", w.Code, w.Body)
	}
	count := func(r *gin.Engine, module string) int {
		w := do(r, http.MethodGet, "/modules/"+module+"/records", "")
		var out struct {
			Data []json.RawMessage `json:"data"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return len(out.Data)
	}
	if n := count(alice, "products"); n != 1 {
		t.Errorf("rep sees %d products, want 1 (the shared price list)", n)
	}

	w := do(alice, http.MethodPost, "/modules/documents/records", `{"name":"Alice NDA"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("rep create document: %d %s", w.Code, w.Body)
	}
	var doc store.ModuleRecord
	_ = json.Unmarshal(w.Body.Bytes(), &doc)
	if doc.Owner != "alice@iag.test" {
		t.Errorf("document owner = %q, want the creating rep", doc.Owner)
	}
	if n := count(alice, "documents"); n != 1 {
		t.Errorf("alice sees %d of her documents, want 1", n)
	}
	if n := count(bob, "documents"); n != 0 {
		t.Errorf("bob sees %d of alice's documents, want 0", n)
	}
	if w := do(bob, http.MethodGet, "/modules/documents/records/"+doc.ID, ""); w.Code != http.StatusNotFound {
		t.Errorf("bob GET alice's document: %d, want 404", w.Code)
	}
	if w := do(bob, http.MethodPatch, "/modules/documents/records/"+doc.ID, `{"name":"mine now"}`); w.Code != http.StatusNotFound {
		t.Errorf("bob PATCH alice's document: %d, want 404", w.Code)
	}
	if w := do(bob, http.MethodDelete, "/modules/documents/records/"+doc.ID, ""); w.Code != http.StatusNotFound {
		t.Errorf("bob DELETE alice's document: %d, want 404", w.Code)
	}
	if n := count(manager, "documents"); n != 1 {
		t.Errorf("manager sees %d documents, want 1", n)
	}
}
