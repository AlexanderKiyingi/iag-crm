package handlers

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	platformevents "github.com/alvor-technologies/iag-platform-go/events"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	crmDB "github.com/iag/crm/backend/db"
	"github.com/iag/crm/backend/internal/config"
	"github.com/iag/crm/backend/internal/consumer"
	"github.com/iag/crm/backend/internal/ctxkeys"
	"github.com/iag/crm/backend/internal/migrate"
	"github.com/iag/crm/backend/internal/models"
	"github.com/iag/crm/backend/internal/platformauth"
	"github.com/iag/crm/backend/internal/store"
)

func holdEnv(typ string, episode int, code, reason string) platformevents.Envelope {
	data := map[string]any{"customerCode": code, "customerName": "Kampala Premium Beverages", "entityId": "ent-1", "reason": reason}
	if typ == store.CreditHoldType {
		data["heldBy"], data["heldAt"] = "Finance", "2026-12-22T08:00:00Z"
	} else {
		data["releasedBy"], data["releasedAt"] = "Finance", "2026-12-22T09:00:00Z"
	}
	return platformevents.Envelope{ID: fmt.Sprintf("%s:ent-1:%s:%d", typ, code, episode), Type: typ, Source: "iag.finance", Data: data}
}

// Finance's credit-hold events stop a held customer's quote being signed or
// deal won, only while FINANCE_CREDIT_HOLD_ENABLED is on.
func TestIntegration_CreditHoldRefusesSigningAndWinning(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migrate.Up(ctx, pool, crmDB.Migrations()); err != nil {
		t.Fatal(err)
	}
	tag := time.Now().Format("150405.000000000")
	code := "CUS-H" + strings.ReplaceAll(tag, ".", "")
	t.Cleanup(func() {
		defer pool.Close()
		for _, q := range []string{
			`DELETE FROM crm_quotes WHERE account_id IN (SELECT id FROM crm_accounts WHERE name LIKE 'Hold Buyer ` + tag + `%')`,
			`DELETE FROM crm_deals WHERE account_id IN (SELECT id FROM crm_accounts WHERE name LIKE 'Hold Buyer ` + tag + `%')`,
			`DELETE FROM crm_accounts WHERE name LIKE 'Hold Buyer ` + tag + `%'`,
			`DELETE FROM crm_finance_credit_holds WHERE customer_code = '` + code + `'`,
		} {
			if _, err := pool.Exec(context.Background(), q); err != nil {
				t.Errorf("cleanup: %v", err)
			}
		}
	})
	repo := store.New(pool)
	fh := &consumer.FinanceHandler{Repo: repo}
	send := func(env platformevents.Envelope) {
		t.Helper()
		if err := fh.Handle(ctx, env); err != nil {
			t.Fatal(err)
		}
	}

	gin.SetMode(gin.TestMode)
	build := func(enabled bool) *gin.Engine {
		api := &API{Repo: repo, Cfg: config.Config{FinanceCreditHoldEnabled: enabled}}
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set(ctxkeys.Claims, &platformauth.Claims{Email: "rep@hold.test", Groups: []string{"crm-sales-rep"}})
		})
		r.POST("/quotes", api.CreateQuote)
		r.GET("/quotes/:id", api.GetQuote)
		r.POST("/quotes/:id/sign", api.SignQuote)
		r.POST("/deals/:id/won", api.MarkDealWon)
		r.GET("/accounts/:id/credit-hold", api.GetAccountCreditHold)
		return r
	}
	on, off := build(true), build(false)
	do := func(r *gin.Engine, method, path string) (int, string) {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		return w.Code, w.Body.String()
	}

	linked, err := repo.CreateAccount(ctx, store.AccountInput{Name: "Hold Buyer " + tag + " A", FinanceCustomerRef: code})
	if err != nil {
		t.Fatal(err)
	}
	unlinked, err := repo.CreateAccount(ctx, store.AccountInput{Name: "Hold Buyer " + tag + " B"})
	if err != nil {
		t.Fatal(err)
	}
	quote := func(acctID string) models.Quote {
		q, err := repo.CreateQuote(ctx, store.QuoteInput{AccountID: acctID, Currency: "USD", Owner: "rep@hold.test",
			LineItems: []models.QuoteLineItem{{Description: "Washed AA", Quantity: 1, Unit: "bag", Price: 100}}})
		if err != nil {
			t.Fatal(err)
		}
		return q
	}

	// Hold: the sign is refused in plain words, the quote stays as it was.
	send(holdEnv(store.CreditHoldType, 1, code, "Invoices 60 days overdue"))
	q1 := quote(linked.ID)
	c, b := do(on, http.MethodPost, "/quotes/"+q1.ID+"/sign")
	if c != http.StatusConflict || !strings.Contains(b, "Kampala Premium Beverages is on credit hold with Finance: Invoices 60 days overdue. Ask Finance to release it.") {
		t.Fatalf("sign while held: %d %s", c, b)
	}
	if got, _ := repo.GetQuote(ctx, q1.ID); got.Status == models.QuoteStatusSigned {
		t.Fatal("refused sign still changed the quote")
	}
	// An account with no Finance ref is never held.
	if c, b := do(on, http.MethodPost, "/quotes/"+quote(unlinked.ID).ID+"/sign"); c != http.StatusOK {
		t.Fatalf("unlinked account: %d %s", c, b)
	}
	// Creating a quote for a held account is allowed, with a warning.
	body := func(id string) string {
		return `{"account_id":"` + id + `","currency":"USD","line_items":[{"description":"Washed AA","quantity":1,"unit":"bag","price":100}]}`
	}
	post := func(r *gin.Engine, payload string) (int, string) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/quotes", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	if c, b := post(on, body(linked.ID)); c != http.StatusCreated || !strings.Contains(b, `"credit_hold":{"on_hold":true,"reason":"Invoices 60 days overdue"`) ||
		!strings.Contains(b, "The quote can be prepared, but it can't be signed until Finance releases the hold.") {
		t.Fatalf("create while held: %d %s", c, b)
	}
	if c, b := do(on, http.MethodGet, "/quotes/"+q1.ID); c != 200 || !strings.Contains(b, `"credit_hold"`) {
		t.Fatalf("get while held: %d %s", c, b)
	}
	if c, b := post(on, body(unlinked.ID)); c != http.StatusCreated || strings.Contains(b, "credit_hold") {
		t.Fatalf("create unlinked: %d %s", c, b)
	}
	if c, b := post(off, body(linked.ID)); c != http.StatusCreated || strings.Contains(b, "credit_hold") {
		t.Fatalf("create switch off: %d %s", c, b)
	}
	// Status endpoint.
	if c, b := do(on, http.MethodGet, "/accounts/"+linked.ID+"/credit-hold"); c != 200 || !strings.Contains(b, `"on_hold":true`) || !strings.Contains(b, `"warning":"Kampala Premium Beverages is on credit hold with Finance: Invoices 60 days overdue. The quote can be prepared`) {
		t.Fatalf("account status: %d %s", c, b)
	}
	// Deal won is refused too.
	deal, err := repo.CreateDeal(ctx, store.DealInput{Name: "Hold deal " + tag, AccountID: linked.ID, Account: linked.Name, Owner: "rep@hold.test", Amount: 100, Currency: "USD"})
	if err != nil {
		t.Fatal(err)
	}
	if c, b := do(on, http.MethodPost, "/deals/"+deal.ID+"/won"); c != http.StatusConflict {
		t.Fatalf("won while held: %d %s", c, b)
	}
	// Switch off: no refusal.
	if c, b := do(off, http.MethodPost, "/quotes/"+q1.ID+"/sign"); c != http.StatusOK {
		t.Fatalf("switch off: %d %s", c, b)
	}

	// Duplicate hold does not overwrite.
	dup := holdEnv(store.CreditHoldType, 1, code, "other reason")
	if changed, _ := repo.ApplyFinanceCreditEvent(ctx, dup.ID, dup.Type, dup.Data); changed {
		t.Fatal("duplicate reported a change")
	}
	if h, _ := repo.CreditHoldFor(ctx, code); h.Reason != "Invoices 60 days overdue" || !h.OnHold {
		t.Fatalf("duplicate overwrote: %+v", h)
	}

	// Out of order: a late release of cycle 1 cannot lift hold 2.
	send(holdEnv(store.CreditHoldType, 2, code, "Overdue again"))
	send(holdEnv(store.CreditReleasedType, 1, code, "late release of cycle 1"))
	if h, _ := repo.CreditHoldFor(ctx, code); !h.OnHold {
		t.Fatalf("release of an older cycle lifted the newer hold: %+v", h)
	}
	if c, _ := do(on, http.MethodPost, "/deals/"+deal.ID+"/won"); c != http.StatusConflict {
		t.Fatalf("still held, got %d", c)
	}

	// Release lifts it; orders allowed; existing records untouched.
	send(holdEnv(store.CreditReleasedType, 2, code, "Paid"))
	if c, b := do(on, http.MethodPost, "/deals/"+deal.ID+"/won"); c != http.StatusOK {
		t.Fatalf("after release: %d %s", c, b)
	}
	// A hold 3 arriving after release 3 is stale.
	send(holdEnv(store.CreditReleasedType, 3, code, "Paid"))
	send(holdEnv(store.CreditHoldType, 3, code, "late"))
	if h, _ := repo.CreditHoldFor(ctx, code); h.OnHold {
		t.Fatalf("late hold re-held after its release: %+v", h)
	}
}
