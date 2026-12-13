package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	crmDB "github.com/iag/crm/backend/db"
	"github.com/iag/crm/backend/internal/ctxkeys"
	"github.com/iag/crm/backend/internal/migrate"
	"github.com/iag/crm/backend/internal/models"
	"github.com/iag/crm/backend/internal/platformauth"
	"github.com/iag/crm/backend/internal/store"
)

type salesSetupEnv struct {
	t    *testing.T
	repo *store.Repository
	r    *gin.Engine
	tag  string
}

func newSalesSetupEnv(t *testing.T) *salesSetupEnv {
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
	if _, err := migrate.Up(ctx, pool, crmDB.Migrations()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	tag := time.Now().Format("150405.000000000")
	// Other tests expect the built-in stage defaults, and store tests wipe
	// crm_accounts: leave nothing behind.
	t.Cleanup(func() {
		defer pool.Close()
		for _, q := range []string{
			`DELETE FROM crm_stage_settings`,
			`DELETE FROM crm_deal_history WHERE deal_id IN (SELECT id FROM crm_deals WHERE name LIKE 'Setup Deal ` + tag + `%')`,
			`DELETE FROM crm_deals WHERE name LIKE 'Setup Deal ` + tag + `%'`,
			`DELETE FROM crm_accounts WHERE name LIKE 'Setup Buyer ` + tag + `%'`,
		} {
			if _, err := pool.Exec(context.Background(), q); err != nil && !strings.Contains(err.Error(), "does not exist") {
				t.Errorf("cleanup: %v", err)
			}
		}
	})
	repo := store.New(pool)
	api := &API{Repo: repo}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(ctxkeys.Claims, &platformauth.Claims{Email: "admin@setup.test", Groups: []string{"crm-administrator"}})
	})
	r.GET("/pipeline-stages", api.ListPipelineStages)
	r.PUT("/pipeline-stages/:stage", api.PutPipelineStage)
	r.DELETE("/pipeline-stages/:stage", api.ResetPipelineStage)
	r.PATCH("/deals/:id", api.PatchDeal)
	r.POST("/accounts", api.CreateAccount)
	r.PATCH("/accounts/:id", api.PatchAccount)
	r.GET("/accounts/:id", api.GetAccount)
	return &salesSetupEnv{t: t, repo: repo, r: r, tag: tag}
}

func (e *salesSetupEnv) call(method, path, body string, out any) (int, string) {
	e.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	e.r.ServeHTTP(w, req)
	if out != nil {
		_ = json.Unmarshal(w.Body.Bytes(), out)
	}
	return w.Code, w.Body.String()
}

func TestIntegration_StageDefaultsAreAdminSettings(t *testing.T) {
	e := newSalesSetupEnv(t)
	ctx := context.Background()

	var st store.StageSetting
	code, body := e.call(http.MethodPut, "/pipeline-stages/proposal", `{"label":"Proposal sent","probability":50}`, &st)
	if code != http.StatusOK || st.Probability != 50 || st.Label != "Proposal sent" || !st.Custom {
		t.Fatalf("set proposal: %d %s", code, body)
	}
	for _, c := range []struct {
		path, body string
		want       int
	}{
		{"/pipeline-stages/won", `{"probability":90}`, http.StatusConflict},
		{"/pipeline-stages/lost", `{"probability":5}`, http.StatusConflict},
		{"/pipeline-stages/nonsense", `{"probability":5}`, http.StatusConflict},
		{"/pipeline-stages/lead", `{"probability":150}`, http.StatusBadRequest},
		{"/pipeline-stages/lead", `{"label":"  "}`, http.StatusBadRequest},
	} {
		if code, body := e.call(http.MethodPut, c.path, c.body, nil); code != c.want {
			t.Fatalf("PUT %s %s: %d %s, want %d", c.path, c.body, code, body, c.want)
		}
	}

	// A new deal in the stage, and a deal moved into it, take the new default.
	created, err := e.repo.CreateDeal(ctx, store.DealInput{Name: "Setup Deal " + e.tag + " a", Stage: models.DealStageProposal})
	if err != nil {
		t.Fatalf("create deal: %v", err)
	}
	if created.Probability != 50 {
		t.Fatalf("created in proposal: probability %d, want 50", created.Probability)
	}
	moved, err := e.repo.CreateDeal(ctx, store.DealInput{Name: "Setup Deal " + e.tag + " b", Stage: models.DealStageLead})
	if err != nil {
		t.Fatalf("create deal: %v", err)
	}
	var d models.Deal
	if code, body := e.call(http.MethodPatch, "/deals/"+moved.ID, `{"stage":"proposal"}`, &d); code != http.StatusOK || d.Probability != 50 {
		t.Fatalf("move to proposal: %d %s, want probability 50", code, body)
	}
	if again, err := e.repo.SetDealStage(ctx, moved.ID, models.DealStageNegotiation); err != nil || again.Probability != 75 {
		t.Fatalf("move to negotiation: %v %d, want built-in 75", err, again.Probability)
	}

	cols, err := e.repo.PipelineBoard(ctx, "", "")
	if err != nil {
		t.Fatalf("board: %v", err)
	}
	labelled := false
	for _, c := range cols {
		labelled = labelled || (c.Stage == models.DealStageProposal && c.Label == "Proposal sent")
	}
	if !labelled {
		t.Fatalf("board column label not taken from settings: %+v", cols)
	}

	var list struct{ Items []store.StageSetting }
	if code, body := e.call(http.MethodGet, "/pipeline-stages", "", &list); code != http.StatusOK || len(list.Items) != 6 {
		t.Fatalf("list: %d %s", code, body)
	}
	if code, body := e.call(http.MethodDelete, "/pipeline-stages/proposal", "", &st); code != http.StatusOK || st.Probability != 58 || st.Custom {
		t.Fatalf("reset: %d %s, want 58", code, body)
	}
}

func TestIntegration_AccountsKeepCustomFields(t *testing.T) {
	e := newSalesSetupEnv(t)
	var a models.Account
	code, body := e.call(http.MethodPost, "/accounts",
		`{"name":"Setup Buyer `+e.tag+`","attrs":{"cf_region":"North","cf_tier":"Gold"}}`, &a)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	if a.Attrs["cf_region"] != "North" {
		t.Fatalf("create kept no attrs: %s", body)
	}
	// A sparse attrs patch merges; other keys survive.
	if code, body := e.call(http.MethodPatch, "/accounts/"+a.ID, `{"attrs":{"cf_tier":"Silver"}}`, &a); code != http.StatusOK {
		t.Fatalf("patch: %d %s", code, body)
	}
	var got models.Account
	if code, body := e.call(http.MethodGet, "/accounts/"+a.ID, "", &got); code != http.StatusOK ||
		got.Attrs["cf_region"] != "North" || got.Attrs["cf_tier"] != "Silver" {
		t.Fatalf("read back: %d %s", code, body)
	}
}
