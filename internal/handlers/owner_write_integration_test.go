package handlers

import (
	"context"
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

func TestIntegration_RepCannotWriteAnotherRepsDeal(t *testing.T) {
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
	if _, err := pool.Exec(ctx, `TRUNCATE crm_accounts, crm_deals CASCADE`); err != nil {
		t.Fatalf("clean: %v", err)
	}
	repo := store.New(pool)
	deal, err := repo.CreateDeal(ctx, store.DealInput{Name: "Alice's deal", Stage: "lead", Owner: "alice@iag.test"})
	if err != nil {
		t.Fatalf("create deal: %v", err)
	}
	api := &API{Repo: repo}

	gin.SetMode(gin.TestMode)
	call := func(email string, groups []string, method, path, body string) int {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set(ctxkeys.Claims, &platformauth.Claims{Email: email, Groups: groups})
		})
		r.PATCH("/deals/:id/stage", api.SetDealStage)
		r.PATCH("/deals/:id", api.PatchDeal)
		r.DELETE("/deals/:id", api.DeleteDeal)
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		return w.Code
	}
	rep := []string{"sales_rep"}
	id := deal.ID

	if code := call("bob@iag.test", rep, http.MethodPatch, "/deals/"+id+"/stage", `{"stage":"qualified"}`); code != http.StatusNotFound {
		t.Fatalf("bob moving alice's deal: got %d, want 404", code)
	}
	if code := call("bob@iag.test", rep, http.MethodPatch, "/deals/"+id, `{"name":"stolen"}`); code != http.StatusNotFound {
		t.Fatalf("bob renaming alice's deal: got %d, want 404", code)
	}
	if code := call("bob@iag.test", rep, http.MethodDelete, "/deals/"+id, ``); code != http.StatusNotFound {
		t.Fatalf("bob deleting alice's deal: got %d, want 404", code)
	}
	got, err := repo.GetDeal(ctx, id)
	if err != nil {
		t.Fatalf("deal gone after refused writes: %v", err)
	}
	if got.Stage != "lead" || got.Name != "Alice's deal" {
		t.Fatalf("refused writes changed the deal: stage=%q name=%q", got.Stage, got.Name)
	}

	if code := call("alice@iag.test", rep, http.MethodPatch, "/deals/"+id+"/stage", `{"stage":"qualified"}`); code != http.StatusOK {
		t.Fatalf("alice moving her own deal: got %d, want 200", code)
	}
	if code := call("md@iag.test", []string{"md"}, http.MethodPatch, "/deals/"+id+"/stage", `{"stage":"proposal"}`); code != http.StatusOK {
		t.Fatalf("managing director moving any deal: got %d, want 200", code)
	}
	if code := call("bob@iag.test", rep, http.MethodPatch, "/deals/not-a-uuid/stage", `{"stage":"qualified"}`); code == http.StatusOK {
		t.Fatalf("unknown id accepted")
	}
}
