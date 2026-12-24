package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	crmDB "github.com/iag/crm/backend/db"
	"github.com/iag/crm/backend/internal/ctxkeys"
	"github.com/iag/crm/backend/internal/financeclient"
	"github.com/iag/crm/backend/internal/migrate"
	"github.com/iag/crm/backend/internal/platformauth"
	"github.com/iag/crm/backend/internal/store"
)

// fakeFinance serves the three Finance routes the credit panel and the
// suggest-to-finance run use, remembers what it was sent, and dedupes
// suggestions on (sourceRef, amount) as the real one does.
type fakeFinance struct {
	mu        sync.Mutex
	limitCode int // status for GET credit-limit (0 = 200)
	batches   [][]financeclient.LimitSuggestion
	seen      map[string]bool
	failBatch int // 1-based batch number to answer 500 on (0 = never)
	known     map[string]bool
}

func (f *fakeFinance) server(t *testing.T) *financeclient.Client {
	f.seen = map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/credit-limit"):
			if f.limitCode != 0 {
				w.WriteHeader(f.limitCode)
				_, _ = w.Write([]byte(`{"error":"Credit limits are not switched on yet."}`))
				return
			}
			if strings.Contains(r.URL.Path, "/NOLIMIT/") {
				_, _ = w.Write([]byte(`{"customerCode":"NOLIMIT","customerName":"Free Buyer","limit":null,"history":[]}`))
				return
			}
			_, _ = w.Write([]byte(`{"customerCode":"CUS-F1","customerName":"Kampala Buyer","limit":{"customerCode":"CUS-F1","limit":"5000000","currency":"UGX","riskClass":"B","setBy":"fin@x","current":true},"history":[]}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/exposure"):
			_, _ = w.Write([]byte(`{"hasLimit":true,"exposure":"1200000.00","available":"3800000.00","overLimit":false}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/ar/credit-limit-suggestions":
			var body struct {
				Suggestions []financeclient.LimitSuggestion `json:"suggestions"`
				Source      string                          `json:"source"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Source != "crm" {
				t.Errorf("source = %q", body.Source)
			}
			f.batches = append(f.batches, body.Suggestions)
			if f.failBatch == len(f.batches) {
				w.WriteHeader(500)
				_, _ = w.Write([]byte(`{"error":"boom"}`))
				return
			}
			res := financeclient.SuggestionResult{UnknownCustomers: []string{}}
			for _, s := range body.Suggestions {
				if f.known != nil && !f.known[s.CustomerCode] {
					res.UnknownCustomers = append(res.UnknownCustomers, s.CustomerCode)
					continue
				}
				k := s.SourceRef + "|" + s.Amount
				if f.seen[k] {
					res.Skipped++
					continue
				}
				f.seen[k] = true
				res.Created++
			}
			_ = json.NewEncoder(w).Encode(res)
		default:
			t.Errorf("unexpected Finance call %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return financeclient.New(financeclient.Config{BaseURL: srv.URL})
}

func credEnv(t *testing.T) (*pgxpool.Pool, *store.Repository, string) {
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
	tag := strings.ReplaceAll(time.Now().Format("150405.000000000"), ".", "")
	t.Cleanup(func() {
		defer pool.Close()
		_, _ = pool.Exec(context.Background(), `DELETE FROM crm_accounts WHERE name LIKE 'CL Buyer `+tag+`%'`)
		_, _ = pool.Exec(context.Background(), `DELETE FROM crm_export_customers WHERE name LIKE 'CL Export `+tag+`%'`)
	})
	return pool, store.New(pool), tag
}

func credRouter(api *API) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(ctxkeys.Claims, &platformauth.Claims{Email: "admin@cl.test", Permissions: []string{"*"}})
	})
	r.POST("/accounts", api.CreateAccount)
	r.PATCH("/accounts/:id", api.PatchAccount)
	r.GET("/accounts/:id", api.GetAccount)
	r.GET("/accounts/:id/finance-credit", api.GetAccountFinanceCredit)
	r.POST("/export-customers", api.CreateExportCustomer)
	r.POST("/admin/credit-limits/suggest-to-finance", api.SuggestCreditLimitsToFinance)
	return r
}

func call(r *gin.Engine, method, path, body string) (int, string) {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

func TestIntegration_FinanceCreditPanel(t *testing.T) {
	_, repo, tag := credEnv(t)
	ctx := context.Background()
	fin := &fakeFinance{}
	api := &API{Repo: repo, Finance: fin.server(t)}
	r := credRouter(api)

	linked, err := repo.CreateAccount(ctx, store.AccountInput{Name: "CL Buyer " + tag + " A", FinanceCustomerRef: "CUS-F1"})
	if err != nil {
		t.Fatal(err)
	}
	unlinked, _ := repo.CreateAccount(ctx, store.AccountInput{Name: "CL Buyer " + tag + " B"})
	nolimit, _ := repo.CreateAccount(ctx, store.AccountInput{Name: "CL Buyer " + tag + " C", FinanceCustomerRef: "nolimit"})

	// Linked: Finance's limit, exposure and headroom.
	c, b := call(r, "GET", "/accounts/"+linked.ID+"/finance-credit", "")
	var got map[string]any
	_ = json.Unmarshal([]byte(b), &got)
	lim, _ := got["limit"].(map[string]any)
	if c != 200 || got["linked"] != true || got["customerCode"] != "CUS-F1" || lim["amount"] != "5000000" || lim["currency"] != "UGX" ||
		got["exposure"] != "1200000.00" || got["available"] != "3800000.00" || got["unavailable"] != false || got["onHold"] != false {
		t.Fatalf("linked: %d %s", c, b)
	}
	// No limit set in Finance: linked, limit null, plain words.
	c, b = call(r, "GET", "/accounts/"+nolimit.ID+"/finance-credit", "")
	if c != 200 || !strings.Contains(b, `"linked":true`) || !strings.Contains(b, `"limit":null`) || !strings.Contains(b, "never checked or refused") {
		t.Fatalf("no limit: %d %s", c, b)
	}
	// Not linked: no Finance call, plain words.
	n := len(fin.batches)
	c, b = call(r, "GET", "/accounts/"+unlinked.ID+"/finance-credit", "")
	if c != 200 || !strings.Contains(b, `"linked":false`) || !strings.Contains(b, "Not linked to a Finance customer, so there is no credit limit.") || strings.Contains(b, linked.ID) {
		t.Fatalf("unlinked: %d %s", c, b)
	}
	_ = n
	// Finance switched off (503): 200 with unavailable.
	fin.limitCode = 503
	c, b = call(r, "GET", "/accounts/"+linked.ID+"/finance-credit", "")
	if c != 200 || !strings.Contains(b, `"unavailable":true`) || !strings.Contains(b, `"available":null`) || !strings.Contains(b, "not switched on") {
		t.Fatalf("switched off: %d %s", c, b)
	}
	// Finance down (connection refused) and not configured: still 200, never 5xx.
	for name, client := range map[string]*financeclient.Client{
		"down":           financeclient.New(financeclient.Config{BaseURL: "http://127.0.0.1:1"}),
		"not configured": financeclient.New(financeclient.Config{}),
	} {
		down := credRouter(&API{Repo: repo, Finance: client})
		c, b = call(down, "GET", "/accounts/"+linked.ID+"/finance-credit", "")
		if c != 200 || !strings.Contains(b, `"unavailable":true`) || !strings.Contains(b, `"available":null`) || !strings.Contains(b, `"linked":true`) {
			t.Fatalf("%s: %d %s", name, c, b)
		}
	}
}

func TestIntegration_CreditLimitWritesRefused(t *testing.T) {
	pool, repo, tag := credEnv(t)
	ctx := context.Background()
	r := credRouter(&API{Repo: repo, Finance: financeclient.New(financeclient.Config{})})
	const words = "Credit limits are set in Finance. Open the account's credit panel to change it."

	// Create (also what the CSV import does): 422, nothing written.
	for _, body := range []string{
		`{"name":"CL Buyer ` + tag + ` X","credit_limit":5000}`,
		`{"name":"CL Buyer ` + tag + ` X","credit_limit":"5000"}`,
		`{"name":"CL Buyer ` + tag + ` X","credit_limit":0}`,
	} {
		if c, b := call(r, "POST", "/accounts", body); c != 422 || !strings.Contains(b, words) {
			t.Fatalf("create %s: %d %s", body, c, b)
		}
	}
	var n int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM crm_accounts WHERE name = $1`, "CL Buyer "+tag+" X").Scan(&n)
	if n != 0 {
		t.Fatalf("refused create still wrote %d row(s)", n)
	}
	// Blank credit_limit is the same as not sending one.
	c, b := call(r, "POST", "/accounts", `{"name":"CL Buyer `+tag+` Y","credit_limit":""}`)
	if c != 201 || strings.Contains(b, `"credit_limit"`) || !strings.Contains(b, `"legacy_credit_limit":0`) {
		t.Fatalf("blank create: %d %s", c, b)
	}
	var created struct{ ID string }
	_ = json.Unmarshal([]byte(b), &created)

	// Patch: 422, and other fields in the same body are not applied either.
	_, _ = pool.Exec(ctx, `UPDATE crm_accounts SET credit_limit = 750 WHERE id = $1`, created.ID)
	if c, b := call(r, "PATCH", "/accounts/"+created.ID, `{"credit_limit":9999,"segment":"Retail"}`); c != 422 || !strings.Contains(b, words) {
		t.Fatalf("patch: %d %s", c, b)
	}
	var lim float64
	var seg string
	_ = pool.QueryRow(ctx, `SELECT credit_limit, segment FROM crm_accounts WHERE id = $1`, created.ID).Scan(&lim, &seg)
	if lim != 750 || seg == "Retail" {
		t.Fatalf("refused patch changed the row: limit %v segment %q", lim, seg)
	}
	// A normal patch still works, and the old value is returned read-only.
	c, b = call(r, "PATCH", "/accounts/"+created.ID, `{"segment":"Retail"}`)
	if c != 200 || !strings.Contains(b, `"legacy_credit_limit":750`) || strings.Contains(b, `"credit_limit"`) {
		t.Fatalf("normal patch: %d %s", c, b)
	}
	// The generic export-customer create refuses it too.
	if c, b := call(r, "POST", "/export-customers", `{"name":"CL Export `+tag+`","credit_limit":100}`); c != 422 || !strings.Contains(b, words) {
		t.Fatalf("export customer: %d %s", c, b)
	}
	// And the store itself no longer has a way to set it.
	if _, err := repo.PatchAccount(ctx, created.ID, map[string]any{"credit_limit": 5.0}); err != nil {
		t.Fatal(err)
	}
	_ = pool.QueryRow(ctx, `SELECT credit_limit FROM crm_accounts WHERE id = $1`, created.ID).Scan(&lim)
	if lim != 750 {
		t.Fatalf("store patch wrote credit_limit: %v", lim)
	}
}

func TestIntegration_SuggestToFinance(t *testing.T) {
	pool, repo, tag := credEnv(t)
	ctx := context.Background()
	// Other tests' leftovers must not be in this run's totals.
	_, _ = pool.Exec(ctx, `UPDATE crm_accounts SET credit_limit = NULL WHERE credit_limit IS NOT NULL AND name NOT LIKE 'CL Buyer %'`)

	mk := func(suffix, ref, currency string, limit float64) string {
		a, err := repo.CreateAccount(ctx, store.AccountInput{Name: "CL Buyer " + tag + " " + suffix, FinanceCustomerRef: ref, Currency: currency})
		if err != nil {
			t.Fatal(err)
		}
		if limit != 0 {
			_, _ = pool.Exec(ctx, `UPDATE crm_accounts SET credit_limit = $2 WHERE id = $1`, a.ID, limit)
		}
		return a.Code
	}
	codeA := mk("A", "cus-a1", "UGX", 5000000)
	codeB := mk("B", "CUS-B1", "USD", 12000.5)
	codeNo := mk("N", "", "UGX", 3000) // no Finance code
	mk("Z", "CUS-Z1", "UGX", 0)        // no legacy limit: not sent

	fin := &fakeFinance{known: map[string]bool{"CUS-A1": true}}
	r := credRouter(&API{Repo: repo, Finance: fin.server(t)})

	c, b := call(r, "POST", "/admin/credit-limits/suggest-to-finance", "")
	var res map[string]any
	_ = json.Unmarshal([]byte(b), &res)
	if c != 200 || res["sent"] != float64(2) || res["created"] != float64(1) || res["batches"] != float64(1) {
		t.Fatalf("first run: %d %s", c, b)
	}
	if u, _ := res["unknownCustomers"].([]any); len(u) != 1 || u[0] != "CUS-B1" {
		t.Fatalf("unknown: %s", b)
	}
	if nf, _ := res["no_finance_code"].([]any); len(nf) != 1 || nf[0].(map[string]any)["code"] != codeNo || nf[0].(map[string]any)["credit_limit"] != "3000" {
		t.Fatalf("no finance code: %s", b)
	}
	sent := fin.batches[0]
	if len(sent) != 2 || sent[0].SourceRef != codeA || sent[0].CustomerCode != "CUS-A1" || sent[0].Amount != "5000000" || sent[0].Currency != "UGX" ||
		sent[1].SourceRef != codeB || sent[1].Amount != "12000.5" || strings.Contains(sent[0].Note, "-") && strings.Count(sent[0].Note, "-") > 3 {
		t.Fatalf("batch content: %+v", sent)
	}
	// Idempotent: a second run sends the same, Finance skips, nothing new.
	fin.known = map[string]bool{"CUS-A1": true, "CUS-B1": true}
	c, b = call(r, "POST", "/admin/credit-limits/suggest-to-finance", "")
	_ = json.Unmarshal([]byte(b), &res)
	if c != 200 || res["created"] != float64(1) /* B now known */ || res["skipped"] != float64(1) {
		t.Fatalf("second run: %d %s", c, b)
	}
	c, b = call(r, "POST", "/admin/credit-limits/suggest-to-finance", "")
	_ = json.Unmarshal([]byte(b), &res)
	if c != 200 || res["created"] != float64(0) || res["skipped"] != float64(2) {
		t.Fatalf("third run: %d %s", c, b)
	}
	// Finance not configured: plain 503, nothing sent.
	off := credRouter(&API{Repo: repo, Finance: financeclient.New(financeclient.Config{})})
	if c, b := call(off, "POST", "/admin/credit-limits/suggest-to-finance", ""); c != 503 || !strings.Contains(b, "nothing was sent") {
		t.Fatalf("not configured: %d %s", c, b)
	}
}

// More than 500 accounts go in batches of 500, and a failed batch stops the
// run with what was already sent, so running it again carries on safely.
func TestIntegration_SuggestToFinanceBatches(t *testing.T) {
	pool, repo, tag := credEnv(t)
	ctx := context.Background()
	_, _ = pool.Exec(ctx, `UPDATE crm_accounts SET credit_limit = NULL WHERE credit_limit IS NOT NULL AND name NOT LIKE 'CL Buyer %'`)
	if _, err := pool.Exec(ctx, `
		INSERT INTO crm_accounts (id, code, name, account_type, finance_customer_ref, credit_limit, created_at, updated_at, last_touch_at)
		SELECT gen_random_uuid(), 'BULK-' || $1 || '-' || lpad(g::text, 4, '0'), 'CL Buyer ' || $1 || ' bulk ' || g, 'Export', 'CUS-' || g, 1000 + g, NOW(), NOW(), NOW()
		  FROM generate_series(1, 1203) g`, tag); err != nil {
		t.Fatal(err)
	}
	fin := &fakeFinance{failBatch: 3}
	r := credRouter(&API{Repo: repo, Finance: fin.server(t)})
	c, b := call(r, "POST", "/admin/credit-limits/suggest-to-finance", "")
	if c != 502 || !strings.Contains(b, "run this again") || !strings.Contains(b, `"sent":1000`) || !strings.Contains(b, `"created":1000`) {
		t.Fatalf("failed batch: %d %s", c, b)
	}
	if len(fin.batches) != 3 || len(fin.batches[0]) != 500 || len(fin.batches[1]) != 500 {
		t.Fatalf("batch sizes: %d batches", len(fin.batches))
	}
	fin.failBatch = 0
	c, b = call(r, "POST", "/admin/credit-limits/suggest-to-finance", "")
	var res map[string]any
	_ = json.Unmarshal([]byte(b), &res)
	if c != 200 || res["sent"] != float64(1203) || res["created"] != float64(203) || res["skipped"] != float64(1000) || res["batches"] != float64(3) {
		t.Fatalf("rerun: %d %s", c, b)
	}
}
