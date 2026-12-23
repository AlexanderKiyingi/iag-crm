package handlers

import (
	"context"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/iag/crm/backend/internal/approvals"
	"github.com/iag/crm/backend/internal/ctxkeys"
	"github.com/iag/crm/backend/internal/platformauth"
)

// With the store on, the seeded discount chain lets exactly the callers
// callerMayApproveQuotes lets through today.
func TestIntegration_SeededQuoteApproversMatchCode(t *testing.T) {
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
	clean := func() {
		for _, tbl := range []string{"approval_chain_changes", "approval_chain_desks", "approval_chains"} {
			_, _ = pool.Exec(ctx, "DELETE FROM "+tbl+" WHERE service = 'crm'")
		}
	}
	clean()
	t.Cleanup(clean)
	st, err := approvals.NewStore(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	off := &API{}
	on := &API{Chains: st}
	gin.SetMode(gin.TestMode)
	cases := []*platformauth.Claims{
		nil,
		{Groups: []string{"crm-administrator"}},
		{Groups: []string{"crm_administrator"}},
		{Groups: []string{"crm-sales-manager"}},
		{Groups: []string{"CRM-Sales-Manager"}},
		{Groups: []string{"md"}}, {Groups: []string{"managing_director"}},
		{Groups: []string{"head_commercial"}}, {Groups: []string{"head-of-commercial"}},
		{Groups: []string{"crm-sales-rep"}}, {Groups: []string{"sales"}},
		{Groups: []string{"crm-marketing"}}, {Groups: []string{"head_marketing"}},
		{Groups: []string{"crm-support"}}, {Groups: []string{"crm-viewer"}},
		{Groups: []string{"unknown"}}, {},
		{IsSuperuser: true},
	}
	for i, cl := range cases {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/", nil)
		if cl != nil {
			cl.Email = "u@x.test"
			c.Set(ctxkeys.Claims, cl)
		}
		want, _ := off.mayApproveQuote(c, "q", nil)
		got, aborted := on.mayApproveQuote(c, "q", nil)
		if aborted || got != want {
			t.Errorf("case %d %+v: chain says %v, code says %v", i, cl, got, want)
		}
	}
	// The one known difference: today the first recognised group decides, so a
	// person in both crm-sales-rep and crm-sales-manager fails closed to rep;
	// the chain checks every group, so they may approve.
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/", nil)
	c.Set(ctxkeys.Claims, &platformauth.Claims{Email: "u@x.test", Groups: []string{"crm-sales-rep", "crm-sales-manager"}})
	if ok, _ := on.mayApproveQuote(c, "q", nil); !ok {
		t.Error("rep+manager groups should approve with the chain on")
	}
	// Discount limit through the handler helper: 15.0 no, 15.1 yes.
	for pct, want := range map[float64]bool{14.9: false, 15: false, 15.1: true, 30: true} {
		got, _, err := on.quoteDiscountNeedsApproval(ctx, pct)
		offGot, _, _ := off.quoteDiscountNeedsApproval(ctx, pct)
		if err != nil || got != want || offGot != want {
			t.Errorf("%.1f%%: chain %v code %v want %v (%v)", pct, got, offGot, want, err)
		}
	}
}
