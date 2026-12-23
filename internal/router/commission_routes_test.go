package router

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	crmDB "github.com/iag/crm/backend/db"
	"github.com/iag/crm/backend/internal/auth"
	"github.com/iag/crm/backend/internal/ctxkeys"
	"github.com/iag/crm/backend/internal/handlers"
	"github.com/iag/crm/backend/internal/migrate"
	"github.com/iag/crm/backend/internal/models"
	"github.com/iag/crm/backend/internal/platformauth"
	"github.com/iag/crm/backend/internal/store"
)

// The full router must build: gin panics at registration on a conflicting
// wildcard, and /commissions/summary|pay|sync sit beside /commissions/:id.
func TestRouterBuildsWithCommissionRoutes(t *testing.T) {
	r := New(Options{})
	want := map[string]bool{
		"GET /v1/commission-plans":         false,
		"POST /v1/commission-plans":        false,
		"PATCH /v1/commission-plans/:id":   false,
		"DELETE /v1/commission-plans/:id":  false,
		"GET /v1/commissions":              false,
		"GET /v1/commissions/summary":      false,
		"POST /v1/commissions/:id/approve": false,
		"POST /v1/commissions/pay":         false,
		"POST /v1/commissions/sync":        false,
	}
	for _, rt := range r.Routes() {
		k := rt.Method + " " + rt.Path
		if _, ok := want[k]; ok {
			want[k] = true
		}
	}
	for k, seen := range want {
		if !seen {
			t.Errorf("route missing: %s", k)
		}
	}
}

func TestCommissionPermissionsAreRegistered(t *testing.T) {
	have := map[string]bool{}
	for _, d := range models.PermissionDescriptors() {
		have[d.Name] = true
	}
	for _, p := range []string{handlers.PermCommissionsRead, handlers.PermCommissionsManage} {
		if !have[p] {
			t.Errorf("%s is enforced by the router but missing from PermissionDescriptors", p)
		}
	}
}

// commissionEngine mounts only the commission routes, with claims injected the
// way PlatformAuth.AttachPrincipal would.
func commissionEngine(api *handlers.API, claims *platformauth.Claims) *gin.Engine {
	gin.SetMode(gin.TestMode)
	auth.SetStrictRBAC(true)
	r := gin.New()
	v1 := r.Group("/v1")
	v1.Use(func(c *gin.Context) {
		if claims != nil {
			c.Set(ctxkeys.Claims, claims)
		}
		c.Next()
	})
	registerCommissionRoutes(v1, api)
	return r
}

// commissionEngineWithChains mounts the stored-chain routes with claims injected.
func commissionEngineWithChains(api *handlers.API, claims *platformauth.Claims) *gin.Engine {
	gin.SetMode(gin.TestMode)
	auth.SetStrictRBAC(true)
	r := gin.New()
	v1 := r.Group("/v1")
	v1.Use(func(c *gin.Context) {
		if claims != nil {
			c.Set(ctxkeys.Claims, claims)
		}
		c.Next()
	})
	api.MountApprovalChains(v1)
	return r
}

func do(t *testing.T, r *gin.Engine, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	out := map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

var (
	repClaims = &platformauth.Claims{
		Email: "rep@http.comm.test", Groups: []string{"crm-sales-rep"},
		Permissions: []string{"commissions.read"},
	}
	managerClaims = &platformauth.Claims{
		Email: "boss@http.comm.test", Groups: []string{"crm-sales-manager"},
		Permissions: []string{"commissions.read", "commissions.manage"},
	}
	noEmailRepClaims = &platformauth.Claims{
		Groups: []string{"crm-sales-rep"}, Permissions: []string{"commissions.read"},
	}
)

// Permission gates need no database: RequirePerm aborts before the handler.
func TestCommissionRoutesArePermissionGated(t *testing.T) {
	api := &handlers.API{}
	rep := commissionEngine(api, repClaims)
	for _, c := range []struct{ method, path string }{
		{http.MethodPost, "/v1/commission-plans"},
		{http.MethodPatch, "/v1/commission-plans/00000000-0000-0000-0000-000000000001"},
		{http.MethodDelete, "/v1/commission-plans/00000000-0000-0000-0000-000000000001"},
		{http.MethodPost, "/v1/commissions/00000000-0000-0000-0000-000000000001/approve"},
		{http.MethodPost, "/v1/commissions/pay"},
		{http.MethodPost, "/v1/commissions/sync"},
	} {
		if code, _ := do(t, rep, c.method, c.path, map[string]any{}); code != http.StatusForbidden {
			t.Errorf("rep %s %s = %d, want 403", c.method, c.path, code)
		}
	}
	none := commissionEngine(api, &platformauth.Claims{Email: "x@y", Permissions: []string{"deals.read"}})
	for _, p := range []string{"/v1/commissions", "/v1/commissions/summary", "/v1/commission-plans"} {
		if code, _ := do(t, none, http.MethodGet, p, nil); code != http.StatusForbidden {
			t.Errorf("no commissions.read GET %s = %d, want 403", p, code)
		}
	}
	// A scoped caller with no email is answered empty, not widened.
	if code, body := do(t, commissionEngine(api, noEmailRepClaims), http.MethodGet, "/v1/commissions", nil); code != http.StatusOK ||
		len(body["data"].([]any)) != 0 {
		t.Errorf("no-email rep: %d %v", code, body)
	}
}

func TestIntegration_CommissionHTTPFlow(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := migrate.Up(ctx, pool, crmDB.Migrations()); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`DELETE FROM crm_commissions`, `DELETE FROM crm_commission_plans`,
		`DELETE FROM crm_deals WHERE owner LIKE '%@http.comm.test'`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	repo := store.New(pool)
	api := &handlers.API{Repo: repo}
	mgr := commissionEngine(api, managerClaims)
	rep := commissionEngine(api, repClaims)

	code, plan := do(t, mgr, http.MethodPost, "/v1/commission-plans", map[string]any{
		"name": "Standard", "rate_pct": 7.5, "owner_id": nil, "currency": nil, "effective_from": "2020-01-01",
	})
	if code != http.StatusCreated || plan["rate_pct"].(float64) != 7.5 || plan["owner_id"] != nil ||
		plan["effective_to"] != nil || plan["active"] != true || plan["effective_from"] != "2020-01-01" {
		t.Fatalf("create plan: %d %v", code, plan)
	}
	if code, body := do(t, mgr, http.MethodPost, "/v1/commission-plans", map[string]any{"name": "x"}); code != http.StatusBadRequest {
		t.Fatalf("invalid plan: %d %v", code, body)
	}

	for _, owner := range []string{"rep@http.comm.test", "other@http.comm.test"} {
		d, err := repo.CreateDeal(ctx, store.DealInput{Name: "D " + owner, Owner: owner, Currency: "USD", Amount: 1000, Stage: "proposal"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := repo.PatchDeal(ctx, d.ID, map[string]any{"stage": "won"}); err != nil {
			t.Fatal(err)
		}
	}

	// Rep sees only their own; ?owner_id= cannot widen it.
	code, list := do(t, rep, http.MethodGet, "/v1/commissions?owner_id=other@http.comm.test", nil)
	if code != http.StatusOK || len(list["data"].([]any)) != 0 {
		t.Fatalf("rep escaped scope: %d %v", code, list)
	}
	code, list = do(t, rep, http.MethodGet, "/v1/commissions", nil)
	data := list["data"].([]any)
	if code != http.StatusOK || len(data) != 1 || list["meta"] == nil {
		t.Fatalf("rep list: %d %v", code, list)
	}
	mine := data[0].(map[string]any)
	if mine["owner_id"] != "rep@http.comm.test" || mine["amount"].(float64) != 75 || mine["status"] != "accrued" {
		t.Fatalf("rep row: %v", mine)
	}
	_, sum := do(t, rep, http.MethodGet, "/v1/commissions/summary", nil)
	if rows := sum["data"].([]any); len(rows) != 1 {
		t.Fatalf("rep summary: %v", sum)
	}
	_, sum = do(t, mgr, http.MethodGet, "/v1/commissions/summary", nil)
	if rows := sum["data"].([]any); len(rows) != 2 {
		t.Fatalf("manager summary: %v", sum)
	}
	if code, _ := do(t, mgr, http.MethodGet, "/v1/commissions?period=June", nil); code != http.StatusBadRequest {
		t.Fatalf("bad period: %d", code)
	}

	id := mine["id"].(string)
	if code, body := do(t, mgr, http.MethodPost, "/v1/commissions/pay", map[string]any{"ids": []string{id}, "payout_ref": "P1"}); code != http.StatusConflict {
		t.Fatalf("pay unapproved: %d %v", code, body)
	}
	if code, body := do(t, mgr, http.MethodPost, "/v1/commissions/"+id+"/approve", nil); code != http.StatusOK || body["status"] != "approved" ||
		body["approved_by"] != "boss@http.comm.test" {
		t.Fatalf("approve: %d %v", code, body)
	}
	if code, _ := do(t, mgr, http.MethodPost, "/v1/commissions/"+id+"/approve", nil); code != http.StatusConflict {
		t.Fatalf("re-approve: %d", code)
	}
	if code, _ := do(t, mgr, http.MethodPost, "/v1/commissions/00000000-0000-0000-0000-000000000009/approve", nil); code != http.StatusNotFound {
		t.Fatalf("approve unknown: %d", code)
	}
	code, paid := do(t, mgr, http.MethodPost, "/v1/commissions/pay", map[string]any{"ids": []string{id}, "payout_ref": "P1"})
	if code != http.StatusOK || len(paid["data"].([]any)) != 1 || paid["data"].([]any)[0].(map[string]any)["payout_ref"] != "P1" {
		t.Fatalf("pay: %d %v", code, paid)
	}

	if code, body := do(t, mgr, http.MethodDelete, "/v1/commission-plans/"+plan["id"].(string), nil); code != http.StatusConflict {
		t.Fatalf("delete referenced plan: %d %v", code, body)
	}
	if code, body := do(t, mgr, http.MethodPatch, "/v1/commission-plans/"+plan["id"].(string), map[string]any{"active": false}); code != http.StatusOK || body["active"] != false {
		t.Fatalf("deactivate: %d %v", code, body)
	}
	if code, body := do(t, mgr, http.MethodPost, "/v1/commissions/sync", nil); code != http.StatusOK || body["created"].(float64) != 0 {
		t.Fatalf("sync: %d %v", code, body)
	}
	if code, body := do(t, rep, http.MethodGet, "/v1/commission-plans", nil); code != http.StatusOK || len(body["data"].([]any)) != 1 {
		t.Fatalf("rep reads plans: %d %v", code, body)
	}
}
