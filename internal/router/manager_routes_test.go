package router

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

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

// A rep holds the CRUD grants that used to open these writes (deals.update,
// leads.update) but not the manager grants that now do.
var (
	targetsRoutingRep = &platformauth.Claims{
		Email: "rep@mgr.routing.test", Groups: []string{"crm-sales-rep"},
		Permissions: []string{"deals.read", "deals.update", "leads.read", "leads.update"},
	}
	targetsRoutingManager = &platformauth.Claims{
		Email: "boss@mgr.routing.test", Groups: []string{"crm-sales-manager"},
		Permissions: []string{"deals.read", "deals.update", "leads.read", "leads.update",
			handlers.PermSalesTargetsManage, handlers.PermRoutingManage},
	}
)

// managerEngine mounts the dashboard (sales targets) and routing routes with
// claims injected the way PlatformAuth.AttachPrincipal would.
func managerEngine(api *handlers.API, claims *platformauth.Claims) *gin.Engine {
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
	registerDashboardRoutes(v1, api)
	registerRoutingRoutes(v1, api)
	return r
}

func TestRouterBuildsWithManagerRoutes(t *testing.T) {
	r := New(Options{})
	want := map[string]bool{
		"PATCH /v1/territories/:id":       false,
		"DELETE /v1/territories/:id":      false,
		"PATCH /v1/assignment-rules/:id":  false,
		"DELETE /v1/assignment-rules/:id": false,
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

func TestManagerPermissionsAreRegistered(t *testing.T) {
	have := map[string]string{}
	for _, d := range models.PermissionDescriptors() {
		have[d.Name] = d.Description
	}
	for p, desc := range map[string]string{
		handlers.PermSalesTargetsManage: "Set and change sales targets",
		handlers.PermRoutingManage:      "Manage territories and lead assignment rules",
	} {
		if have[p] != desc {
			t.Errorf("%s: descriptor %q, want %q", p, have[p], desc)
		}
	}
}

const someID = "00000000-0000-0000-0000-000000000001"

var managerWrites = []struct {
	method, path, perm string
}{
	{http.MethodPost, "/v1/sales-targets", handlers.PermSalesTargetsManage},
	{http.MethodPatch, "/v1/sales-targets/" + someID, handlers.PermSalesTargetsManage},
	{http.MethodDelete, "/v1/sales-targets/" + someID, handlers.PermSalesTargetsManage},
	{http.MethodPost, "/v1/territories", handlers.PermRoutingManage},
	{http.MethodPatch, "/v1/territories/" + someID, handlers.PermRoutingManage},
	{http.MethodDelete, "/v1/territories/" + someID, handlers.PermRoutingManage},
	{http.MethodPost, "/v1/assignment-rules", handlers.PermRoutingManage},
	{http.MethodPatch, "/v1/assignment-rules/" + someID, handlers.PermRoutingManage},
	{http.MethodDelete, "/v1/assignment-rules/" + someID, handlers.PermRoutingManage},
}

// Permission gates need no database: RequirePerm aborts before the handler.
func TestManagerWritesRefuseRep(t *testing.T) {
	rep := managerEngine(&handlers.API{}, targetsRoutingRep)
	for _, w := range managerWrites {
		code, body := do(t, rep, w.method, w.path, map[string]any{"name": "x", "owner_email": "x@y"})
		if code != http.StatusForbidden {
			t.Errorf("rep %s %s = %d, want 403", w.method, w.path, code)
			continue
		}
		if !strings.Contains(fmt.Sprint(body), w.perm) {
			t.Errorf("rep %s %s: 403 does not name %s: %v", w.method, w.path, w.perm, body)
		}
	}
}

// A manager passes the gate. Without a database the proof is that the
// handler's own validation answers (400), not the gate (403).
func TestManagerWritesPassTheGate(t *testing.T) {
	mgr := managerEngine(&handlers.API{}, targetsRoutingManager)
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPost, "/v1/sales-targets", map[string]any{}},
		{http.MethodPost, "/v1/territories", map[string]any{}},
		{http.MethodPatch, "/v1/territories/" + someID, map[string]any{"name": " "}},
		{http.MethodPost, "/v1/assignment-rules", map[string]any{}},
		{http.MethodPatch, "/v1/assignment-rules/" + someID, map[string]any{"owner_email": ""}},
		{http.MethodPatch, "/v1/assignment-rules/" + someID, map[string]any{"min_score": "high"}},
	} {
		if code, body := do(t, mgr, c.method, c.path, c.body); code != http.StatusBadRequest {
			t.Errorf("manager %s %s = %d, want 400 from the handler: %v", c.method, c.path, code, body)
		}
	}
	// Reads stay on deals.read / leads.read: a caller with only those is let in
	// as far as the gate (the handler then needs a database, so stop there).
	none := managerEngine(&handlers.API{}, &platformauth.Claims{Email: "x@y", Permissions: []string{"accounts.read"}})
	for _, p := range []string{"/v1/sales-targets", "/v1/territories", "/v1/assignment-rules"} {
		if code, _ := do(t, none, http.MethodGet, p, nil); code != http.StatusForbidden {
			t.Errorf("GET %s without read grant = %d, want 403", p, code)
		}
	}
}

func TestIntegration_ManagerTargetsAndRoutingHTTPFlow(t *testing.T) {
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
	region := fmt.Sprintf("http-route-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM crm_assignment_rules WHERE region = $1`, region)
		_, _ = pool.Exec(bg, `DELETE FROM crm_territories WHERE region = $1`, region)
		_, _ = pool.Exec(bg, `DELETE FROM crm_sales_targets WHERE owner = 'rep@mgr.routing.test'`)
	})
	api := &handlers.API{Repo: store.New(pool)}
	mgr := managerEngine(api, targetsRoutingManager)
	rep := managerEngine(api, targetsRoutingRep)

	// Sales targets: manager writes, rep reads.
	code, target := do(t, mgr, http.MethodPost, "/v1/sales-targets", map[string]any{
		"name": "Q1 rep", "period": "2026-Q1", "target_usd": 1000, "owner": "rep@mgr.routing.test",
	})
	if code != http.StatusCreated {
		t.Fatalf("create target: %d %v", code, target)
	}
	tid := target["id"].(string)
	if code, body := do(t, mgr, http.MethodPatch, "/v1/sales-targets/"+tid, map[string]any{"target_usd": 2000}); code != http.StatusOK || body["target_usd"].(float64) != 2000 {
		t.Fatalf("patch target: %d %v", code, body)
	}
	if code, _ := do(t, rep, http.MethodPatch, "/v1/sales-targets/"+tid, map[string]any{"target_usd": 9}); code != http.StatusForbidden {
		t.Fatalf("rep patch target: %d", code)
	}
	if code, _ := do(t, rep, http.MethodGet, "/v1/sales-targets", nil); code != http.StatusOK {
		t.Fatalf("rep list targets: %d", code)
	}
	if code, _ := do(t, mgr, http.MethodDelete, "/v1/sales-targets/"+tid, nil); code != http.StatusNoContent {
		t.Fatalf("delete target: %d", code)
	}

	// Territories.
	code, terr := do(t, mgr, http.MethodPost, "/v1/territories", map[string]any{"name": "T " + region, "region": region, "owner_email": "t@route.test"})
	if code != http.StatusCreated {
		t.Fatalf("create territory: %d %v", code, terr)
	}
	trid := terr["id"].(string)
	code, patched := do(t, mgr, http.MethodPatch, "/v1/territories/"+trid, map[string]any{"owner_email": "t2@route.test"})
	if code != http.StatusOK || patched["owner_email"] != "t2@route.test" || patched["name"] != "T "+region ||
		patched["region"] != region || patched["id"] != trid || patched["created_at"] == nil || patched["updated_at"] == nil {
		t.Fatalf("patch territory: %d %v", code, patched)
	}
	if code, _ := do(t, mgr, http.MethodPatch, "/v1/territories/not-an-id", map[string]any{"name": "x"}); code != http.StatusNotFound {
		t.Fatalf("patch unknown territory: %d", code)
	}

	// Assignment rules.
	code, rule := do(t, mgr, http.MethodPost, "/v1/assignment-rules", map[string]any{"name": "R " + region, "region": region, "owner_email": "r@route.test"})
	if code != http.StatusCreated {
		t.Fatalf("create rule: %d %v", code, rule)
	}
	rid := rule["id"].(string)
	code, prule := do(t, mgr, http.MethodPatch, "/v1/assignment-rules/"+rid, map[string]any{"active": false, "priority": 5, "segment": "retail"})
	if code != http.StatusOK || prule["active"] != false || prule["priority"].(float64) != 5 || prule["segment"] != "retail" ||
		prule["owner_email"] != "r@route.test" || prule["name"] != "R "+region || prule["min_score"].(float64) != 0 {
		t.Fatalf("patch rule: %d %v", code, prule)
	}
	if code, _ := do(t, rep, http.MethodDelete, "/v1/assignment-rules/"+rid, nil); code != http.StatusForbidden {
		t.Fatalf("rep delete rule: %d", code)
	}
	if code, _ := do(t, mgr, http.MethodDelete, "/v1/assignment-rules/"+rid, nil); code != http.StatusNoContent {
		t.Fatalf("delete rule: %d", code)
	}
	if code, _ := do(t, mgr, http.MethodDelete, "/v1/assignment-rules/"+rid, nil); code != http.StatusNotFound {
		t.Fatalf("re-delete rule: %d", code)
	}
	if code, _ := do(t, mgr, http.MethodDelete, "/v1/territories/"+trid, nil); code != http.StatusNoContent {
		t.Fatalf("delete territory: %d", code)
	}
	if code, _ := do(t, mgr, http.MethodDelete, "/v1/territories/"+trid, nil); code != http.StatusNotFound {
		t.Fatalf("re-delete territory: %d", code)
	}
	if code, body := do(t, rep, http.MethodGet, "/v1/assignment-rules", nil); code != http.StatusOK {
		t.Fatalf("rep list rules: %d %v", code, body)
	}

	// Every routing patch and delete above was audited.
	var n int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM crm_audit_entries
		WHERE (action, detail) IN (
			('TerritoryUpdated', 'updated territory ' || $1),
			('TerritoryDeleted', 'deleted territory ' || $1),
			('AssignmentRuleUpdated', 'updated assignment_rule ' || $2),
			('AssignmentRuleDeleted', 'deleted assignment_rule ' || $2))`,
		trid, rid).Scan(&n); err != nil {
		t.Fatalf("audit count: %v", err)
	}
	if n != 4 {
		t.Errorf("audit rows for routing patch/delete = %d, want 4", n)
	}
}
