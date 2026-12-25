package router

import (
	"context"
	"net/http"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/iag/crm/backend/internal/approvals"
	"github.com/iag/crm/backend/internal/handlers"
	"github.com/iag/crm/backend/internal/platformauth"
)

// The shared chain routes mount beside the existing /admin and /commissions
// routes without a gin clash, and are permission gated.
func TestApprovalChainRoutesMount(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	st, err := approvals.NewStore(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, tbl := range []string{"approval_chain_changes", "approval_chain_desks", "approval_chains"} {
			_, _ = pool.Exec(ctx, "DELETE FROM "+tbl+" WHERE service = 'crm'")
		}
	})
	api := &handlers.API{Chains: st}
	r := New(Options{API: api}) // gin panics here on a clash
	want := map[string]bool{
		"GET /v1/approval-chains": false, "GET /v1/approval-chains/:chain": false,
		"GET /v1/admin/approval-chains": false, "PUT /v1/admin/approval-chains/:chain": false,
		"POST /v1/admin/approval-chains/:chain/confirm": false,
		"GET /v1/admin/approval-chains/:chain/history":  false,
		"DELETE /v1/admin/approval-chains/:chain/draft": false,
		"POST /v1/admin/approval-chains/reload":         false,
		"GET /v1/admin/audit":                           false,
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
	rep := &platformauth.Claims{Email: "r@x.test", Groups: []string{"crm-sales-rep"}, Permissions: []string{"quotes.read"}}
	if code, _ := do(t, commissionEngineWithChains(api, rep), http.MethodGet, "/v1/admin/approval-chains", nil); code != http.StatusForbidden {
		t.Errorf("admin list without approval_chains.manage = %d, want 403", code)
	}
	adm := &platformauth.Claims{Email: "a@x.test", Groups: []string{"crm-administrator"}, Permissions: []string{"approval_chains.manage"}}
	if code, _ := do(t, commissionEngineWithChains(api, adm), http.MethodGet, "/v1/admin/approval-chains", nil); code != http.StatusOK {
		t.Errorf("admin list with permission = %d, want 200", code)
	}
	if code, _ := do(t, commissionEngineWithChains(api, rep), http.MethodGet, "/v1/approval-chains", nil); code != http.StatusOK {
		t.Errorf("read list for a signed-in user = %d, want 200", code)
	}
}
