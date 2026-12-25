package approvals

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/alvor-technologies/iag-platform-go/approvalchain"
	"github.com/alvor-technologies/iag-platform-go/approvalchain/chainstore"
)

func testStore(t *testing.T) (*chainstore.Store, *pgxpool.Pool) {
	t.Helper()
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
	st, err := chainstore.New(pool, ServiceName, Defaults(), chainstore.WithRefresh(0))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	clean := func() {
		for _, tbl := range []string{"approval_chain_changes", "approval_chain_desks", "approval_chains"} {
			_, _ = pool.Exec(ctx, "DELETE FROM "+tbl+" WHERE service = $1", ServiceName)
		}
	}
	clean()
	t.Cleanup(clean)
	if err := st.Seed(ctx); err != nil {
		t.Fatal(err)
	}
	return st, pool
}

func disc(pct float64) approvalchain.Options {
	return approvalchain.Options{Measures: map[string]float64{MeasureDiscountPct: pct}}
}

func TestSeededDiscountChainMatchesCode(t *testing.T) {
	st, _ := testStore(t)
	ctx := context.Background()
	eng, _ := st.Engine(ctx)
	ch, _ := eng.Registry().Get(ChainQuoteDiscount)
	// Today: more than 15% (one decimal) needs a manager.
	for pct, want := range map[float64]bool{0: false, 14.9: false, 15.0: false, 15.1: true, 16: true, 50: true} {
		if got := len(ch.Engaged(disc(pct))) > 0; got != want {
			t.Errorf("%.1f%%: needs approval = %v, want %v", pct, got, want)
		}
	}
	mgr := approvalchain.Actor{ID: "m@x", Roles: []string{"head_commercial"}}
	rep := approvalchain.Actor{ID: "r@x", Roles: []string{"sales_rep"}, Groups: []string{"crm-sales-rep"}}
	if _, err := Decide(ctx, st, ChainQuoteDiscount, mgr, disc(20), ""); err != nil {
		t.Fatalf("manager: %v", err)
	}
	if _, err := Decide(ctx, st, ChainQuoteDiscount, rep, disc(20), ""); !IsDenied(err) {
		t.Fatalf("rep: %v", err)
	}
	// Nothing engages below the limit, but approving still needs a desk holder.
	if _, err := Decide(ctx, st, ChainQuoteDiscount, rep, disc(0), ""); !IsDenied(err) {
		t.Fatalf("rep, no discount: %v", err)
	}
	if _, err := Decide(ctx, st, ChainQuoteDiscount, mgr, disc(0), ""); err != nil {
		t.Fatalf("manager, no discount: %v", err)
	}
	if _, err := Decide(ctx, st, ChainQuoteDiscount, approvalchain.Actor{ID: "su", Admin: true}, disc(0), ""); err != nil {
		t.Fatalf("superuser: %v", err)
	}
}

func TestEditingTheLimitChangesNewDecisions(t *testing.T) {
	st, _ := testStore(t)
	ctx := context.Background()
	def, err := st.ActiveOne(ctx, ChainQuoteDiscount)
	if err != nil {
		t.Fatal(err)
	}
	def.Desks[0].MinValue = 10
	if _, err := st.Draft(ctx, ChainQuoteDiscount, def, "a@x", "lower the limit"); err != nil {
		t.Fatal(err)
	}
	// Not money: the same person may confirm.
	if _, err := st.Confirm(ctx, ChainQuoteDiscount, "a@x", "", false); err != nil {
		t.Fatal(err)
	}
	eng, _ := st.Engine(ctx)
	ch, _ := eng.Registry().Get(ChainQuoteDiscount)
	if len(ch.Engaged(disc(9.9))) != 0 || len(ch.Engaged(disc(10))) != 1 {
		t.Fatal("limit 10 not in effect")
	}
}

func TestSeniorDeskDecidesDeepDiscounts(t *testing.T) {
	st, _ := testStore(t)
	ctx := context.Background()
	def, _ := st.ActiveOne(ctx, ChainQuoteDiscount)
	def.Desks = append(def.Desks, chainstore.DeskDef{Key: "md", Label: "MD", Groups: []string{"md-only"}, Measure: MeasureDiscountPct, MinValue: 40})
	if _, err := st.Draft(ctx, ChainQuoteDiscount, def, "a@x", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Confirm(ctx, ChainQuoteDiscount, "a@x", "", false); err != nil {
		t.Fatal(err)
	}
	mgr := approvalchain.Actor{ID: "m@x", Roles: []string{"head_commercial"}}
	md := approvalchain.Actor{ID: "d@x", Groups: []string{"md-only"}}
	if _, err := Decide(ctx, st, ChainQuoteDiscount, mgr, disc(20), ""); err != nil {
		t.Fatalf("manager at 20: %v", err)
	}
	if _, err := Decide(ctx, st, ChainQuoteDiscount, mgr, disc(45), ""); !IsDenied(err) {
		t.Fatalf("manager at 45 should be refused: %v", err)
	}
	if d, err := Decide(ctx, st, ChainQuoteDiscount, md, disc(45), ""); err != nil || d.Desk != "md" {
		t.Fatalf("md at 45: %v %+v", err, d)
	}
}

func TestCommissionChainIsPermissionGatedAndMoney(t *testing.T) {
	st, _ := testStore(t)
	ctx := context.Background()
	can := func(code string) bool { return code == "commissions.manage" }
	with := approvalchain.Actor{ID: "b@x", Roles: []string{"authenticated"}, HasPerm: can}
	without := approvalchain.Actor{ID: "r@x", Roles: []string{"authenticated"}, HasPerm: func(string) bool { return false }}
	opt := approvalchain.Options{Amount: 1_000_000}
	if _, err := Decide(ctx, st, ChainCommission, with, opt, "owner@x"); err != nil {
		t.Fatalf("holder: %v", err)
	}
	// The requester approving their own commission is allowed today.
	own := with
	own.ID = "owner@x"
	if _, err := Decide(ctx, st, ChainCommission, own, opt, "owner@x"); err != nil {
		t.Fatalf("own commission: %v", err)
	}
	if _, err := Decide(ctx, st, ChainCommission, without, opt, ""); !IsDenied(err) {
		t.Fatalf("no permission: %v", err)
	}
	// Money chain: a second person confirms.
	def, _ := st.ActiveOne(ctx, ChainCommission)
	if !def.MovesMoney {
		t.Fatal("commission chain must move money")
	}
	def.Desks[0].Label = "Commission approver (renamed)"
	if _, err := st.Draft(ctx, ChainCommission, def, "a@x", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Confirm(ctx, ChainCommission, "a@x", "", true); !errors.Is(err, chainstore.ErrSameConfirmer) {
		t.Fatalf("same confirmer: %v", err)
	}
	if _, err := st.Confirm(ctx, ChainCommission, "b@x", "", false); !errors.Is(err, chainstore.ErrMayNotConfirm) {
		t.Fatalf("may not: %v", err)
	}
	if _, err := st.Confirm(ctx, ChainCommission, "b@x", "", true); err != nil {
		t.Fatalf("second person: %v", err)
	}
}
