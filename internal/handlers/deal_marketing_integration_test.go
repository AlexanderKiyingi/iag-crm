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

func handlerTestRepo(t *testing.T) (*store.Repository, *pgxpool.Pool) {
	t.Helper()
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
	if _, err := pool.Exec(ctx, `TRUNCATE crm_accounts, crm_deals, crm_personas, crm_budget_plans, crm_events CASCADE`); err != nil {
		t.Fatalf("clean: %v", err)
	}
	return store.New(pool), pool
}

type testCaller func(email string, groups []string, method, path, body string) (int, map[string]any)

func newTestCaller(api *API) testCaller {
	gin.SetMode(gin.TestMode)
	return func(email string, groups []string, method, path, body string) (int, map[string]any) {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set(ctxkeys.Claims, &platformauth.Claims{Email: email, Groups: groups})
		})
		r.GET("/pipeline/board", api.PipelineBoard)
		r.PATCH("/deals/:id", api.PatchDeal)
		r.PATCH("/deals/:id/stage", api.SetDealStage)
		r.POST("/personas", api.CreatePersona)
		r.GET("/personas/:id", api.GetPersona)
		r.PATCH("/personas/:id", api.PatchPersona)
		r.PATCH("/quotes/:id", api.PatchQuote)
		r.DELETE("/personas/:id", api.DeletePersona)
		r.PATCH("/events/:id", api.PatchMarketingEvent)
		r.POST("/events", api.CreateEvent)
		r.POST("/marketing/budget", api.CreateBudgetPlan)
		r.PATCH("/marketing/budget/:id", api.PatchBudgetPlan)
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
}

func TestIntegration_PipelineBoardIsScopedForReps(t *testing.T) {
	repo, _ := handlerTestRepo(t)
	ctx := context.Background()
	for _, in := range []store.DealInput{
		{Name: "Alice 1", Stage: "lead", Owner: "alice@iag.test", Amount: 10},
		{Name: "Bob 1", Stage: "lead", Owner: "bob@iag.test", Amount: 20},
		{Name: "Bob 2", Stage: "proposal", Owner: "bob@iag.test", Amount: 30},
	} {
		if _, err := repo.CreateDeal(ctx, in); err != nil {
			t.Fatalf("create: %v", err)
		}
	}
	call := newTestCaller(&API{Repo: repo})
	owners := func(body map[string]any) (names []string, count int) {
		for _, col := range body["columns"].([]any) {
			c := col.(map[string]any)
			count += int(c["count"].(float64))
			for _, d := range c["deals"].([]any) {
				names = append(names, d.(map[string]any)["owner"].(string))
			}
		}
		return
	}
	rep := []string{"sales_rep"}
	for _, path := range []string{"/pipeline/board", "/pipeline/board?owner=bob@iag.test"} {
		code, body := call("alice@iag.test", rep, http.MethodGet, path, "")
		if code != http.StatusOK {
			t.Fatalf("%s: %d", path, code)
		}
		names, count := owners(body)
		if count != 1 || len(names) != 1 || names[0] != "alice@iag.test" {
			t.Fatalf("rep board %s: owners=%v count=%d", path, names, count)
		}
		if sum := body["summary"].(map[string]any); sum["deal_count"] != float64(1) {
			t.Fatalf("rep summary not scoped: %v", sum)
		}
	}
	code, body := call("md@iag.test", []string{"md"}, http.MethodGet, "/pipeline/board?owner=bob@iag.test", "")
	if names, count := owners(body); code != http.StatusOK || count != 2 || len(names) != 2 {
		t.Fatalf("md filtered board: code=%d owners=%v count=%d", code, names, count)
	}
	if body["column_cap"] != float64(store.PipelineBoardCap) {
		t.Fatalf("column_cap missing: %v", body["column_cap"])
	}
}

func TestIntegration_ReopeningBookedWonDealIs409(t *testing.T) {
	repo, _ := handlerTestRepo(t)
	ctx := context.Background()
	deal, err := repo.CreateDeal(ctx, store.DealInput{Name: "Booked", Stage: "negotiation"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := repo.SetDealStage(ctx, deal.ID, "won"); err != nil {
		t.Fatalf("won: %v", err)
	}
	if err := repo.SetDealFinanceARRef(ctx, deal.ID, "AR-9"); err != nil {
		t.Fatalf("ar: %v", err)
	}
	call := newTestCaller(&API{Repo: repo})
	md := []string{"md"}
	if code, _ := call("md@iag.test", md, http.MethodPatch, "/deals/"+deal.ID+"/stage", `{"stage":"proposal"}`); code != http.StatusConflict {
		t.Fatalf("stage reopen: %d, want 409", code)
	}
	if code, _ := call("md@iag.test", md, http.MethodPatch, "/deals/"+deal.ID, `{"stage":"lost"}`); code != http.StatusConflict {
		t.Fatalf("patch reopen: %d, want 409", code)
	}
}

func TestIntegration_MarketingEditsStatusesAndFields(t *testing.T) {
	repo, _ := handlerTestRepo(t)
	call := newTestCaller(&API{Repo: repo})
	md := []string{"md"}
	const unknown = "6f1c2a3b-0000-4000-8000-000000000001"

	// Unknown and malformed ids are 404, not 500.
	for _, p := range []string{"/personas/" + unknown, "/personas/not-a-uuid", "/events/" + unknown, "/marketing/budget/" + unknown} {
		if code, _ := call("md@iag.test", md, http.MethodPatch, p, `{"name":"x"}`); code != http.StatusNotFound {
			t.Fatalf("PATCH %s: %d, want 404", p, code)
		}
	}
	if code, _ := call("md@iag.test", md, http.MethodPatch, "/personas/"+unknown, `{}`); code != http.StatusNotFound {
		t.Fatalf("empty PATCH of unknown id: %d, want 404", code)
	}
	if code, _ := call("md@iag.test", md, http.MethodDelete, "/personas/"+unknown, ``); code != http.StatusNotFound {
		t.Fatalf("DELETE unknown: %d, want 404", code)
	}

	// Persona: seniority and content_tags now round-trip through PATCH.
	code, created := call("md@iag.test", md, http.MethodPost, "/personas", `{"name":"Roaster buyer","seniority":"mid"}`)
	if code != http.StatusCreated {
		t.Fatalf("create persona: %d", code)
	}
	pid := created["id"].(string)
	code, row := call("md@iag.test", md, http.MethodPatch, "/personas/"+pid, `{"seniority":"senior","content_tags":["cupping","specialty"]}`)
	if code != http.StatusOK || row["seniority"] != "senior" || row["content_tags"] != "cupping, specialty" {
		t.Fatalf("persona patch: %d %v", code, row)
	}
	if _, got := call("md@iag.test", md, http.MethodGet, "/personas/"+pid, ""); got["seniority"] != "senior" || got["name"] != "Roaster buyer" {
		t.Fatalf("persona read-back: %v", got)
	}
	// Bad input is 400 with a message.
	for _, body := range []string{`{"name":null}`, `{"seniority":7}`, `{"content_tags":{"a":1}}`} {
		if code, out := call("md@iag.test", md, http.MethodPatch, "/personas/"+pid, body); code != http.StatusBadRequest {
			t.Fatalf("persona %s: %d %v, want 400", body, code, out)
		}
	}

	// Events: budget/target/dates were create-only or unsettable.
	code, ev := call("md@iag.test", md, http.MethodPost, "/events", `{"name":"Expo","budget_usd":100,"starts_on":"2027-03-01"}`)
	if code != http.StatusCreated {
		t.Fatalf("create event: %d %v", code, ev)
	}
	code, row = call("md@iag.test", md, http.MethodPatch, "/events/"+ev["id"].(string), `{"budget_usd":250,"mql_target":40,"ends_on":"2027-03-03"}`)
	if code != http.StatusOK || row["budget_usd"] != float64(250) || row["mql_target"] != float64(40) ||
		row["starts_on"] != "2027-03-01" || row["ends_on"] != "2027-03-03" {
		t.Fatalf("event patch: %d %v", code, row)
	}
	for _, body := range []string{`{"mql_target":"lots"}`, `{"starts_on":"tomorrow"}`, `{"mql_target":1.5}`} {
		if code, _ := call("md@iag.test", md, http.MethodPatch, "/events/"+ev["id"].(string), body); code != http.StatusBadRequest {
			t.Fatalf("event %s: %d, want 400", body, code)
		}
	}

	// Budget: amounts and targets patchable; quarter validated.
	if code, _ := call("md@iag.test", md, http.MethodPost, "/marketing/budget", `{"name":"B","quarter":"someday"}`); code != http.StatusBadRequest {
		t.Fatalf("budget create bad quarter: %d", code)
	}
	code, b := call("md@iag.test", md, http.MethodPost, "/marketing/budget", `{"name":"B","quarter":"Q2 2027","channels":{"email":10}}`)
	if code != http.StatusCreated {
		t.Fatalf("budget create: %d %v", code, b)
	}
	code, row = call("md@iag.test", md, http.MethodPatch, "/marketing/budget/"+b["id"].(string), `{"channels":{"social":5},"won_target":900}`)
	if code != http.StatusOK || row["won_target"] != float64(900) {
		t.Fatalf("budget patch: %d %v", code, row)
	}
	if ch := row["channels"].(map[string]any); ch["email"] != float64(10) || ch["social"] != float64(5) {
		t.Fatalf("budget channels: %v", ch)
	}
	if code, _ := call("md@iag.test", md, http.MethodPatch, "/marketing/budget/"+b["id"].(string), `{"quarter":"later"}`); code != http.StatusBadRequest {
		t.Fatalf("budget bad quarter patch: %d", code)
	}
}
