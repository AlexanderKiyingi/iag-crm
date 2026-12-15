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

// The test caller is picked per request: X-Test-Role rep | manager.
const (
	approvalRep     = "rep@approval.test"
	approvalManager = "manager@approval.test"
)

type approvalEnv struct {
	t    *testing.T
	repo *store.Repository
	r    *gin.Engine
	tag  string
}

func newApprovalEnv(t *testing.T) *approvalEnv {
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
	// Leave nothing behind: store tests wipe crm_accounts, which quotes reference.
	t.Cleanup(func() {
		defer pool.Close()
		for _, q := range []string{
			`DELETE FROM crm_quotes WHERE account_id IN (SELECT id FROM crm_accounts WHERE name LIKE 'Approval Buyer ` + tag + `%')`,
			`DELETE FROM crm_accounts WHERE name LIKE 'Approval Buyer ` + tag + `%'`,
			`DELETE FROM crm_module_records WHERE module = 'products' AND name = 'Washed AA ` + tag + `'`,
		} {
			if _, err := pool.Exec(context.Background(), q); err != nil {
				t.Errorf("cleanup: %v", err)
			}
		}
	})
	repo := store.New(pool)
	api := &API{Repo: repo}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		if c.GetHeader("X-Test-Role") == "manager" {
			c.Set(ctxkeys.Claims, &platformauth.Claims{Email: approvalManager, Groups: []string{"crm-sales-manager"}})
		} else {
			c.Set(ctxkeys.Claims, &platformauth.Claims{Email: approvalRep, Groups: []string{"crm-sales-rep"}})
		}
	})
	r.PATCH("/quotes/:id", api.PatchQuote)
	r.POST("/quotes/:id/send", api.SendQuote)
	r.POST("/quotes/:id/sign", api.SignQuote)
	return &approvalEnv{t: t, repo: repo, r: r, tag: tag}
}

func (e *approvalEnv) call(role, method, path, body string) (int, models.Quote, string) {
	e.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Test-Role", role)
	w := httptest.NewRecorder()
	e.r.ServeHTTP(w, req)
	var q models.Quote
	_ = json.Unmarshal(w.Body.Bytes(), &q)
	return w.Code, q, w.Body.String()
}

// product lists a product at 100 USD under a SKU unique to this run.
func (e *approvalEnv) product() string {
	e.t.Helper()
	sku := "SKU-" + e.tag
	if _, err := e.repo.CreateModuleRecord(context.Background(), "products", store.ModuleRecordInput{
		Name: "Washed AA " + e.tag, Status: "active",
		Values: map[string]any{"sku": sku, "price": 100, "currency": "USD"},
	}); err != nil {
		e.t.Fatalf("create product: %v", err)
	}
	return sku
}

// quote is owned by the rep and priced at `price` per unit of the product.
func (e *approvalEnv) quote(sku string, price float64) models.Quote {
	e.t.Helper()
	ctx := context.Background()
	acct, err := e.repo.CreateAccount(ctx, store.AccountInput{Name: "Approval Buyer " + e.tag + time.Now().Format(".000000000")})
	if err != nil {
		e.t.Fatalf("create account: %v", err)
	}
	q, err := e.repo.CreateQuote(ctx, store.QuoteInput{
		AccountID: acct.ID, Currency: "USD", Owner: approvalRep,
		LineItems: []models.QuoteLineItem{{Description: "Washed AA", LotRef: sku, Quantity: 10, Unit: "bag", Price: price}},
	})
	if err != nil {
		e.t.Fatalf("create quote: %v", err)
	}
	return q
}

func TestIntegration_RepCannotApproveAQuote(t *testing.T) {
	e := newApprovalEnv(t)
	q := e.quote(e.product(), 80)

	code, _, body := e.call("rep", http.MethodPatch, "/quotes/"+q.ID, `{"status":"approved"}`)
	if code != http.StatusForbidden {
		t.Fatalf("rep approves: %d %s, want 403", code, body)
	}
	code, got, body := e.call("manager", http.MethodPatch, "/quotes/"+q.ID, `{"status":"approved"}`)
	if code != http.StatusOK || got.Status != models.QuoteStatusApproved {
		t.Fatalf("manager approves: %d %s", code, body)
	}
	// The rep's edit form re-sends the status it was given: not a new approval.
	code, _, body = e.call("rep", http.MethodPatch, "/quotes/"+q.ID, `{"status":"approved","notes":"call Friday"}`)
	if code != http.StatusOK {
		t.Fatalf("rep re-saves an approved quote: %d %s", code, body)
	}
}

func TestIntegration_DeepDiscountIsSentOnlyOnceApproved(t *testing.T) {
	e := newApprovalEnv(t)
	q := e.quote(e.product(), 80) // 20% under list

	code, _, body := e.call("rep", http.MethodPost, "/quotes/"+q.ID+"/send", "")
	if code != http.StatusConflict || !strings.Contains(body, "20.0%") {
		t.Fatalf("send unapproved: %d %s, want 409 naming 20.0%%", code, body)
	}
	if code, _, body := e.call("manager", http.MethodPatch, "/quotes/"+q.ID, `{"status":"approved"}`); code != http.StatusOK {
		t.Fatalf("approve: %d %s", code, body)
	}
	code, got, body := e.call("rep", http.MethodPost, "/quotes/"+q.ID+"/send", "")
	if code != http.StatusOK || got.Status != models.QuoteStatusSent {
		t.Fatalf("send approved: %d %s", code, body)
	}
	code, got, body = e.call("rep", http.MethodPost, "/quotes/"+q.ID+"/sign", "")
	if code != http.StatusOK || got.Status != models.QuoteStatusSigned {
		t.Fatalf("sign: %d %s", code, body)
	}
}

func TestIntegration_SmallDiscountSendsWithoutApproval(t *testing.T) {
	e := newApprovalEnv(t)
	q := e.quote(e.product(), 85) // exactly 15%: within the limit

	code, got, body := e.call("rep", http.MethodPost, "/quotes/"+q.ID+"/send", "")
	if code != http.StatusOK || got.Status != models.QuoteStatusSent {
		t.Fatalf("send draft: %d %s", code, body)
	}
}

func TestIntegration_RepricingAnApprovedQuoteReopensReview(t *testing.T) {
	e := newApprovalEnv(t)
	sku := e.product()
	q := e.quote(sku, 95)
	if code, _, body := e.call("manager", http.MethodPatch, "/quotes/"+q.ID, `{"status":"approved"}`); code != http.StatusOK {
		t.Fatalf("approve: %d %s", code, body)
	}
	lines := `{"line_items":[{"description":"Washed AA","lot_ref":"` + sku + `","quantity":10,"unit":"bag","price":50}]}`
	code, got, body := e.call("rep", http.MethodPatch, "/quotes/"+q.ID, lines)
	if code != http.StatusOK || got.Status != models.QuoteStatusInReview {
		t.Fatalf("rep reprices approved quote: %d %s, want in_review", code, body)
	}
	if code, _, body := e.call("rep", http.MethodPost, "/quotes/"+q.ID+"/send", ""); code != http.StatusConflict {
		t.Fatalf("send repriced quote: %d %s, want 409", code, body)
	}
}
