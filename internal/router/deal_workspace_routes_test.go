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
	"github.com/iag/crm/backend/internal/platformauth"
	"github.com/iag/crm/backend/internal/store"
)

// /deals/slippage sits beside /deals/:id; gin panics at registration on a
// conflict, so building the full router is the test.
func TestRouterBuildsWithDealWorkspaceRoutes(t *testing.T) {
	r := New(Options{})
	want := map[string]bool{
		"GET /v1/deals/slippage":           false,
		"GET /v1/deals/:id/history":        false,
		"POST /v1/deals/:id/lost":          false,
		"GET /v1/notification-preferences": false,
		"PUT /v1/notification-preferences": false,
	}
	for _, rt := range r.Routes() {
		if _, ok := want[rt.Method+" "+rt.Path]; ok {
			want[rt.Method+" "+rt.Path] = true
		}
	}
	for k, seen := range want {
		if !seen {
			t.Errorf("route missing: %s", k)
		}
	}
}

func dwEngine(api *handlers.API, claims *platformauth.Claims) *gin.Engine {
	gin.SetMode(gin.TestMode)
	auth.SetStrictRBAC(true)
	r := gin.New()
	v1 := r.Group("/v1")
	v1.Use(func(c *gin.Context) {
		if claims != nil {
			c.Set(ctxkeys.Claims, claims)
		}
		c.Request = c.Request.WithContext(store.WithActor(c.Request.Context(), auth.ActorName(c)))
		c.Next()
	})
	v1.POST("/deals", auth.RequirePerm("deals.create"), api.CreateDeal)
	v1.PATCH("/deals/:id", auth.RequirePerm("deals.update"), api.PatchDeal)
	v1.GET("/deals/:id", auth.RequirePerm("deals.read"), api.GetDeal)
	registerDealWorkspaceRoutes(v1, api)
	return r
}

func dwDo(t *testing.T, r *gin.Engine, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	switch b := body.(type) {
	case nil:
	case string:
		buf.WriteString(b)
	default:
		_ = json.NewEncoder(&buf).Encode(b)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	out := map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func TestDealWorkspaceRoutesAreGated(t *testing.T) {
	api := &handlers.API{}
	anon := dwEngine(api, nil)
	for _, m := range []string{http.MethodGet, http.MethodPut} {
		if code, _ := dwDo(t, anon, m, "/v1/notification-preferences", map[string]any{}); code != http.StatusUnauthorized {
			t.Errorf("anonymous %s preferences = %d, want 401", m, code)
		}
	}
	reader := dwEngine(api, &platformauth.Claims{Email: "r@dw.test", Permissions: []string{"deals.read"}})
	if code, _ := dwDo(t, reader, http.MethodPost, "/v1/deals/00000000-0000-0000-0000-000000000001/lost", map[string]any{"reason": "x"}); code != http.StatusForbidden {
		t.Errorf("lost without deals.update = %d, want 403", code)
	}
	none := dwEngine(api, &platformauth.Claims{Email: "n@dw.test", Permissions: []string{"accounts.read"}})
	for _, p := range []string{"/v1/deals/slippage", "/v1/deals/00000000-0000-0000-0000-000000000001/history"} {
		if code, _ := dwDo(t, none, http.MethodGet, p, nil); code != http.StatusForbidden {
			t.Errorf("GET %s without deals.read = %d, want 403", p, code)
		}
	}
	// Validation answers before any store call. The writer is a sales manager
	// (unscoped): a scoped rep's PATCH first loads the deal's owner
	// (ownerMayWrite), which needs a store.
	writer := dwEngine(api, &platformauth.Claims{Email: "w@dw.test", Groups: []string{"crm-sales-manager"}, Permissions: []string{"deals.read", "deals.update", "deals.create"}})
	if code, _ := dwDo(t, writer, http.MethodPost, "/v1/deals/00000000-0000-0000-0000-000000000001/lost", map[string]any{"reason": "  "}); code != http.StatusBadRequest {
		t.Errorf("blank reason = %d, want 400", code)
	}
	if code, _ := dwDo(t, writer, http.MethodGet, "/v1/deals/slippage?period=2026-13", nil); code != http.StatusBadRequest {
		t.Errorf("bad period = %d, want 400", code)
	}
	for _, body := range []map[string]any{
		{"forecast_category": "maybe"},
		{"next_step_due": "next week"},
		{"next_step": 5},
		{"line_items": []any{map[string]any{"quantity": -1}}},
		{"line_items": "lots"},
	} {
		if code, _ := dwDo(t, writer, http.MethodPatch, "/v1/deals/00000000-0000-0000-0000-000000000001", body); code != http.StatusBadRequest {
			t.Errorf("PATCH %v = %d, want 400", body, code)
		}
	}
	if code, _ := dwDo(t, writer, http.MethodPost, "/v1/deals", map[string]any{"name": "x", "forecast_category": "maybe"}); code != http.StatusBadRequest {
		t.Errorf("POST bad forecast = %d, want 400", code)
	}
}

func TestIntegration_DealWorkspaceHTTPFlow(t *testing.T) {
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
	if _, err := pool.Exec(ctx, `DELETE FROM crm_deals WHERE owner LIKE '%@http.dw.test'`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM crm_notification_preferences WHERE user_key LIKE '%@http.dw.test'`); err != nil {
		t.Fatal(err)
	}
	api := &handlers.API{Repo: store.New(pool)}
	mgr := dwEngine(api, &platformauth.Claims{Name: "Mia Manager", Email: "mia@http.dw.test",
		Groups: []string{"crm-sales-manager"}, Permissions: []string{"deals.read", "deals.create", "deals.update"}})
	rep := dwEngine(api, &platformauth.Claims{Email: "rob@http.dw.test",
		Groups: []string{"crm-sales-rep"}, Permissions: []string{"deals.read", "deals.create", "deals.update"}})

	// Form clients send numbers as strings.
	code, deal := dwDo(t, mgr, http.MethodPost, "/v1/deals", map[string]any{
		"name": "HTTP deal", "owner": "mia@http.dw.test", "stage": "proposal", "amount": "5",
		"close_date": "2026-12-01", "next_step": "Call buyer", "next_step_due": "2026-12-05",
		"line_items": []any{map[string]any{"product": "AA", "quantity": "4", "unit_price": "12.5", "discount_pct": "0", "term_months": nil}},
	})
	if code != http.StatusCreated {
		t.Fatalf("create = %d %v", code, deal)
	}
	id := deal["id"].(string)
	if deal["amount"] != 50.0 || deal["next_step_due"] != "2026-12-05" || deal["forecast_category"] != "best_case" ||
		deal["forecast_category_set"] != false || deal["lost_reason"] != nil || deal["closed_at"] != nil {
		t.Errorf("created deal = %v", deal)
	}
	items := deal["line_items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["total"] != 50.0 {
		t.Errorf("line items = %v", items)
	}

	if code, _ := dwDo(t, mgr, http.MethodPatch, "/v1/deals/"+id, map[string]any{"forecast_category": "commit", "probability": 80.0}); code != http.StatusOK {
		t.Fatalf("patch = %d", code)
	}
	// A rep cannot close another rep's deal or read its history.
	if code, _ := dwDo(t, rep, http.MethodPost, "/v1/deals/"+id+"/lost", map[string]any{"reason": "nope"}); code != http.StatusNotFound {
		t.Errorf("rep lost other's deal = %d, want 404", code)
	}
	if code, _ := dwDo(t, rep, http.MethodGet, "/v1/deals/"+id+"/history", nil); code != http.StatusNotFound {
		t.Errorf("rep history of other's deal = %d, want 404", code)
	}
	code, lost := dwDo(t, mgr, http.MethodPost, "/v1/deals/"+id+"/lost", map[string]any{"reason": "Budget cut"})
	if code != http.StatusOK || lost["stage"] != "lost" || lost["lost_reason"] != "Budget cut" || lost["lost_at"] == nil || lost["closed_at"] == nil {
		t.Fatalf("lost = %d %v", code, lost)
	}
	code, hist := dwDo(t, mgr, http.MethodGet, "/v1/deals/"+id+"/history", nil)
	if code != http.StatusOK {
		t.Fatalf("history = %d", code)
	}
	rows := hist["data"].([]any)
	top := rows[0].(map[string]any)
	if top["changed_by"] != "Mia Manager" || top["changed_at"] == nil {
		t.Errorf("newest history row = %v", top)
	}
	seen := map[string]bool{}
	for _, r := range rows {
		m := r.(map[string]any)
		seen[m["field"].(string)+":"+jsonStr(m["to"])] = true
	}
	for _, k := range []string{`stage:"lost"`, `stage:"proposal"`, `probability:80`, `forecast_category:"commit"`, `amount:50`, `close_date:"2026-12-01"`} {
		if !seen[k] {
			t.Errorf("history lacks %s (have %v)", k, seen)
		}
	}

	code, sl := dwDo(t, mgr, http.MethodGet, "/v1/deals/slippage?period=2026-Q4", nil)
	if code != http.StatusOK || sl["meta"].(map[string]any)["period"] != "2026-Q4" {
		t.Errorf("slippage = %d %v", code, sl)
	}

	// Preferences are per caller.
	code, p := dwDo(t, rep, http.MethodGet, "/v1/notification-preferences", nil)
	ev := p["data"].(map[string]any)["events"].(map[string]any)
	if code != http.StatusOK || len(ev) != 8 || ev["deal_won"].(map[string]any)["in_app"] != true || ev["deal_won"].(map[string]any)["email"] != false {
		t.Fatalf("default prefs = %d %v", code, p)
	}
	if code, _ := dwDo(t, rep, http.MethodPut, "/v1/notification-preferences", `{"events":{"deal_won":{"email":true}},"x":1}`); code != http.StatusBadRequest {
		t.Errorf("unknown key = %d, want 400", code)
	}
	if code, _ := dwDo(t, rep, http.MethodPut, "/v1/notification-preferences", `{"events":{"deal_won":{"email":true,"in_app":false}}}`); code != http.StatusOK {
		t.Errorf("put = %d", code)
	}
	_, p = dwDo(t, rep, http.MethodGet, "/v1/notification-preferences", nil)
	if w := p["data"].(map[string]any)["events"].(map[string]any)["deal_won"].(map[string]any); w["email"] != true || w["in_app"] != false {
		t.Errorf("rep prefs = %v", w)
	}
	_, p = dwDo(t, mgr, http.MethodGet, "/v1/notification-preferences", nil)
	if w := p["data"].(map[string]any)["events"].(map[string]any)["deal_won"].(map[string]any); w["email"] != false {
		t.Errorf("manager saw the rep's prefs: %v", w)
	}
}

func jsonStr(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
