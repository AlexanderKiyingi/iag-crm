package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/iag/crm/backend/internal/models"
)

// Commission tests own their tables and use their own owner emails, so they do
// not depend on (or disturb) the rest of the suite's fixtures.

func commissionReset(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	for _, q := range []string{
		`DELETE FROM crm_commissions`,
		`DELETE FROM crm_commission_plans`,
		`DELETE FROM crm_deals WHERE owner LIKE '%@comm.test'`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("reset %q: %v", q, err)
		}
	}
}

func mustPlan(t *testing.T, repo *Repository, body map[string]any) CommissionPlan {
	t.Helper()
	p, err := repo.CreateCommissionPlan(context.Background(), body)
	if err != nil {
		t.Fatalf("create plan %v: %v", body, err)
	}
	return p
}

func mustDeal(t *testing.T, repo *Repository, owner, currency string, amount float64) models.Deal {
	t.Helper()
	d, err := repo.CreateDeal(context.Background(), DealInput{
		Name: "Deal " + owner, Account: "Comm Co", Owner: owner, Currency: currency,
		Amount: amount, Stage: models.DealStageNegotiation,
	})
	if err != nil {
		t.Fatalf("create deal: %v", err)
	}
	return d
}

func liveCommissions(t *testing.T, repo *Repository, owner string) []Commission {
	t.Helper()
	items, _, err := repo.ListCommissions(context.Background(), CommissionFilter{OwnerID: owner, Limit: 200})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	return items
}

func TestIntegration_CommissionAccruesOnWinAndReversesOnReopen(t *testing.T) {
	pool := testPool(t)
	commissionReset(t, pool)
	ctx := context.Background()
	repo := New(pool)

	everyone := mustPlan(t, repo, map[string]any{"name": "Standard", "rate_pct": 2.5, "effective_from": "2020-01-01"})
	own := mustPlan(t, repo, map[string]any{
		"name": "Ann special", "rate_pct": 5, "owner_id": "ann@comm.test", "effective_from": "2020-01-01",
	})

	// PATCH stage=won (the path the clients use).
	d := mustDeal(t, repo, "ann@comm.test", "UGX", 1_000_000)
	if got := liveCommissions(t, repo, "ann@comm.test"); len(got) != 0 {
		t.Fatalf("open deal accrued: %+v", got)
	}
	if _, err := repo.PatchDeal(ctx, d.ID, map[string]any{"stage": "won"}); err != nil {
		t.Fatalf("patch won: %v", err)
	}
	got := liveCommissions(t, repo, "ann@comm.test")
	if len(got) != 1 {
		t.Fatalf("want 1 accrual, got %d", len(got))
	}
	c := got[0]
	if c.PlanID == nil || *c.PlanID != own.ID {
		t.Fatalf("owner plan must beat everyone plan; got plan %v (everyone=%s own=%s)", c.PlanID, everyone.ID, own.ID)
	}
	if c.Amount != 50_000 || c.Currency != "UGX" || c.RatePct != 5 || c.DealAmount != 1_000_000 {
		t.Fatalf("amount/currency wrong: %+v", c)
	}
	if c.Status != CommissionAccrued || c.DealName == "" || c.AccountName != "Comm Co" || c.OwnerName != "ann@comm.test" {
		t.Fatalf("snapshot wrong: %+v", c)
	}

	// Idempotent: re-saving the won deal, and the dedicated verb, add nothing.
	if _, err := repo.PatchDeal(ctx, d.ID, map[string]any{"stage": "won", "notes": "x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.SetDealStage(ctx, d.ID, models.DealStageWon); err != nil {
		t.Fatal(err)
	}
	if created, err := repo.SyncDealCommission(ctx, d.ID); err != nil || created {
		t.Fatalf("sync of an accrued deal: created=%v err=%v", created, err)
	}
	if got := liveCommissions(t, repo, "ann@comm.test"); len(got) != 1 {
		t.Fatalf("accrual duplicated: %d rows", len(got))
	}

	// An edit of a won deal's amount follows while still accrued.
	if _, err := repo.PatchDeal(ctx, d.ID, map[string]any{"amount": 2_000_000.0}); err != nil {
		t.Fatal(err)
	}
	c, _ = repo.GetCommission(ctx, c.ID)
	if c.Amount != 100_000 || c.DealAmount != 2_000_000 {
		t.Fatalf("accrued row did not follow the deal amount: %+v", c)
	}

	// Reopen: unpaid accrual reversed with a reason.
	if _, err := repo.PatchDeal(ctx, d.ID, map[string]any{"stage": "negotiation"}); err != nil {
		t.Fatal(err)
	}
	c, _ = repo.GetCommission(ctx, c.ID)
	if c.Status != CommissionReversed || c.ReversedAt == nil || c.Reason == nil || *c.Reason == "" {
		t.Fatalf("reopen did not reverse: %+v", c)
	}

	// Re-win via SetDealStage: a fresh accrual; the reversed row stays as history.
	if _, err := repo.SetDealStage(ctx, d.ID, models.DealStageWon); err != nil {
		t.Fatal(err)
	}
	got = liveCommissions(t, repo, "ann@comm.test")
	if len(got) != 2 {
		t.Fatalf("want reversed + new accrual, got %d", len(got))
	}
	var fresh Commission
	for _, x := range got {
		if x.Status == CommissionAccrued {
			fresh = x
		}
	}
	if fresh.ID == "" || fresh.ID == c.ID {
		t.Fatalf("no fresh accrual after re-win: %+v", got)
	}

	// Approve, lose: approved (unpaid) is reversed too.
	if _, err := repo.ApproveCommission(ctx, fresh.ID, "boss@comm.test"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.PatchDeal(ctx, d.ID, map[string]any{"stage": "lost"}); err != nil {
		t.Fatal(err)
	}
	fresh, _ = repo.GetCommission(ctx, fresh.ID)
	if fresh.Status != CommissionReversed || fresh.Reason == nil || *fresh.Reason != "deal lost" {
		t.Fatalf("lost did not reverse the approved accrual: %+v", fresh)
	}
}

func TestIntegration_CommissionPlanChoice(t *testing.T) {
	pool := testPool(t)
	commissionReset(t, pool)
	ctx := context.Background()
	repo := New(pool)

	// No plan: no accrual, and a created-as-won deal goes through the hook too.
	d, err := repo.CreateDeal(ctx, DealInput{Name: "No plan", Owner: "bob@comm.test", Currency: "USD", Amount: 100, Stage: "won"})
	if err != nil {
		t.Fatal(err)
	}
	if got := liveCommissions(t, repo, "bob@comm.test"); len(got) != 0 {
		t.Fatalf("accrued with no plan: %+v", got)
	}

	// Inactive, future, expired and other-currency plans do not match.
	mustPlan(t, repo, map[string]any{"name": "Off", "rate_pct": 9, "active": false, "effective_from": "2020-01-01"})
	mustPlan(t, repo, map[string]any{"name": "Future", "rate_pct": 9, "effective_from": "2999-01-01"})
	mustPlan(t, repo, map[string]any{"name": "Expired", "rate_pct": 9, "effective_from": "2020-01-01", "effective_to": "2020-12-31"})
	mustPlan(t, repo, map[string]any{"name": "UGX only", "rate_pct": 9, "currency": "ugx", "effective_from": "2020-01-01"})
	if res, err := repo.SyncCommissions(ctx); err != nil || res.Created != 0 {
		t.Fatalf("sync matched a non-matching plan: %+v %v", res, err)
	}

	// A matching everyone-plan; sync backfills exactly once.
	usd := mustPlan(t, repo, map[string]any{"name": "USD", "rate_pct": 10, "currency": "USD", "effective_from": "2020-01-01"})
	res, err := repo.SyncCommissions(ctx)
	if err != nil || res.Created != 1 {
		t.Fatalf("sync: %+v %v", res, err)
	}
	if res, err := repo.SyncCommissions(ctx); err != nil || res.Created != 0 || res.Scanned != 0 {
		t.Fatalf("second sync not idempotent: %+v %v", res, err)
	}
	got := liveCommissions(t, repo, "bob@comm.test")
	if len(got) != 1 || got[0].PlanID == nil || *got[0].PlanID != usd.ID || got[0].Amount != 10 || got[0].DealID == nil || *got[0].DealID != d.ID {
		t.Fatalf("backfilled accrual wrong: %+v", got)
	}

	// The referenced plan cannot be deleted; deactivating it is fine.
	if err := repo.DeleteCommissionPlan(ctx, usd.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("delete referenced plan: want ErrConflict, got %v", err)
	}
	if p, err := repo.PatchCommissionPlan(ctx, usd.ID, map[string]any{"active": false}); err != nil || p.Active {
		t.Fatalf("deactivate: %+v %v", p, err)
	}
	// An unreferenced plan deletes; a second delete is not found.
	spare := mustPlan(t, repo, map[string]any{"name": "Spare", "rate_pct": 1})
	if err := repo.DeleteCommissionPlan(ctx, spare.ID); err != nil {
		t.Fatalf("delete spare: %v", err)
	}
	if err := repo.DeleteCommissionPlan(ctx, spare.ID); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("second delete: want ErrNoRows, got %v", err)
	}
	if spare.EffectiveFrom != time.Now().UTC().Format("2006-01-02") || spare.EffectiveTo != nil || spare.OwnerID != nil {
		t.Fatalf("plan defaults wrong: %+v", spare)
	}

	// Validation.
	for _, body := range []map[string]any{
		{"rate_pct": 1},
		{"name": "x"},
		{"name": "x", "rate_pct": 101},
		{"name": "x", "rate_pct": 1, "currency": "dollars"},
		{"name": "x", "rate_pct": 1, "effective_from": "2026-05-01", "effective_to": "2026-04-01"},
		{"name": "x", "rate_pct": 1, "effective_from": "May"},
	} {
		if _, err := repo.CreateCommissionPlan(ctx, body); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("create %v: want ErrInvalidInput, got %v", body, err)
		}
	}
}

func TestIntegration_CommissionApproveAndPay(t *testing.T) {
	pool := testPool(t)
	commissionReset(t, pool)
	ctx := context.Background()
	repo := New(pool)
	mustPlan(t, repo, map[string]any{"name": "All", "rate_pct": 10, "effective_from": "2020-01-01"})

	var ids []string
	for _, amt := range []float64{100, 200, 300} {
		d := mustDeal(t, repo, "cat@comm.test", "USD", amt)
		if _, err := repo.SetDealStage(ctx, d.ID, models.DealStageWon); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range liveCommissions(t, repo, "cat@comm.test") {
		ids = append(ids, c.ID)
	}
	if len(ids) != 3 {
		t.Fatalf("want 3 accruals, got %d", len(ids))
	}

	// Pay before approval: 409, nothing paid.
	if _, err := repo.PayCommissions(ctx, ids[:1], "PAY-1"); !errors.Is(err, ErrNotApproved) || !errors.Is(err, ErrConflict) {
		t.Fatalf("pay unapproved: want ErrNotApproved, got %v", err)
	}
	for _, id := range ids[:2] {
		c, err := repo.ApproveCommission(ctx, id, "boss@comm.test")
		if err != nil || c.Status != CommissionApproved || c.ApprovedAt == nil || c.ApprovedBy == nil || *c.ApprovedBy != "boss@comm.test" {
			t.Fatalf("approve: %+v %v", c, err)
		}
	}
	// Approving twice is a conflict; an unknown id is not found.
	if _, err := repo.ApproveCommission(ctx, ids[0], "boss@comm.test"); !errors.Is(err, ErrConflict) {
		t.Fatalf("re-approve: want ErrConflict, got %v", err)
	}
	if _, err := repo.ApproveCommission(ctx, repo.NewID(), "boss@comm.test"); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("approve unknown: want ErrNoRows, got %v", err)
	}

	// All-or-nothing: one unapproved id in the batch blocks the whole batch.
	if _, err := repo.PayCommissions(ctx, ids, "PAY-1"); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("mixed batch: want ErrNotApproved, got %v", err)
	}
	for _, id := range ids[:2] {
		if c, _ := repo.GetCommission(ctx, id); c.Status != CommissionApproved {
			t.Fatalf("mixed batch paid %s anyway: %+v", id, c)
		}
	}
	if _, err := repo.PayCommissions(ctx, []string{ids[0], repo.NewID()}, "PAY-1"); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("unknown id in batch: want ErrNoRows, got %v", err)
	}
	if _, err := repo.PayCommissions(ctx, ids[:2], " "); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("blank payout_ref: want ErrInvalidInput, got %v", err)
	}
	paid, err := repo.PayCommissions(ctx, append(ids[:2:2], ids[0]), "PAY-1")
	if err != nil || len(paid) != 2 {
		t.Fatalf("pay: %d rows, %v", len(paid), err)
	}
	for _, c := range paid {
		if c.Status != CommissionPaid || c.PaidAt == nil || c.PayoutRef == nil || *c.PayoutRef != "PAY-1" {
			t.Fatalf("paid row wrong: %+v", c)
		}
	}

	// A paid accrual survives the deal being reopened and deleted.
	paidRow := paid[0]
	if _, err := repo.PatchDeal(ctx, *paidRow.DealID, map[string]any{"stage": "proposal"}); err != nil {
		t.Fatal(err)
	}
	if c, _ := repo.GetCommission(ctx, paidRow.ID); c.Status != CommissionPaid {
		t.Fatalf("reopen touched a paid accrual: %+v", c)
	}
	// Re-winning does not accrue twice while the paid row is live.
	if _, err := repo.PatchDeal(ctx, *paidRow.DealID, map[string]any{"stage": "won"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.DeleteDeal(ctx, *paidRow.DealID); err != nil {
		t.Fatal(err)
	}
	if c, err := repo.GetCommission(ctx, paidRow.ID); err != nil || c.Status != CommissionPaid || c.DealID != nil || c.DealName == "" {
		t.Fatalf("paid accrual after deal delete: %+v %v", c, err)
	}
	// The still-accrued third one is reversed when its deal is deleted.
	third, _ := repo.GetCommission(ctx, ids[2])
	if err := repo.DeleteDeal(ctx, *third.DealID); err != nil {
		t.Fatal(err)
	}
	if c, _ := repo.GetCommission(ctx, ids[2]); c.Status != CommissionReversed || c.Reason == nil || *c.Reason != "deal deleted" {
		t.Fatalf("deleted deal's accrual: %+v", c)
	}
}

func TestIntegration_CommissionSummaryAndScope(t *testing.T) {
	pool := testPool(t)
	commissionReset(t, pool)
	ctx := context.Background()
	repo := New(pool)
	mustPlan(t, repo, map[string]any{"name": "All", "rate_pct": 10, "effective_from": "2020-01-01"})

	win := func(owner, cur string, amt float64) Commission {
		d := mustDeal(t, repo, owner, cur, amt)
		if _, err := repo.SetDealStage(ctx, d.ID, models.DealStageWon); err != nil {
			t.Fatal(err)
		}
		var c Commission
		if err := pool.QueryRow(ctx, `SELECT id::text FROM crm_commissions WHERE deal_id = $1`, d.ID).Scan(&c.ID); err != nil {
			t.Fatal(err)
		}
		return c
	}
	a1 := win("dan@comm.test", "USD", 1000)
	win("dan@comm.test", "USD", 500)
	win("dan@comm.test", "UGX", 2_000_000)
	win("eve@comm.test", "USD", 300)
	if _, err := repo.ApproveCommission(ctx, a1.ID, "boss@comm.test"); err != nil {
		t.Fatal(err)
	}
	// One of eve's in a different month, to prove the period filter.
	old := win("eve@comm.test", "USD", 9999)
	if _, err := pool.Exec(ctx, `UPDATE crm_commissions SET won_at = '2025-01-15T10:00:00Z' WHERE id = $1`, old.ID); err != nil {
		t.Fatal(err)
	}

	period := time.Now().UTC().Format("2006-01")
	rows, err := repo.CommissionSummary(ctx, CommissionFilter{Period: period})
	if err != nil {
		t.Fatal(err)
	}
	type key struct{ owner, cur string }
	by := map[key]CommissionSummaryRow{}
	for _, r := range rows {
		by[key{r.OwnerID, r.Currency}] = r
	}
	if len(rows) != 3 {
		t.Fatalf("want 3 owner×currency rows, got %+v", rows)
	}
	if r := by[key{"dan@comm.test", "USD"}]; r.DealsWon != 2 || r.Approved != 100 || r.Accrued != 50 || r.Paid != 0 {
		t.Fatalf("dan USD: %+v", r)
	}
	if r := by[key{"dan@comm.test", "UGX"}]; r.DealsWon != 1 || r.Accrued != 200_000 {
		t.Fatalf("dan UGX (must not be added to USD): %+v", r)
	}
	if r := by[key{"eve@comm.test", "USD"}]; r.DealsWon != 1 || r.Accrued != 30 {
		t.Fatalf("eve USD (period filter): %+v", r)
	}

	// Scope: a rep sees only their own rows, and ?owner_id= cannot widen it.
	mine, total, err := repo.ListCommissions(ctx, CommissionFilter{ScopeOwner: "EVE@comm.test", Limit: 50})
	if err != nil || total != 2 || len(mine) != 2 {
		t.Fatalf("scoped list: %d/%d %v", len(mine), total, err)
	}
	escaped, total, _ := repo.ListCommissions(ctx, CommissionFilter{ScopeOwner: "eve@comm.test", OwnerID: "dan@comm.test"})
	if total != 0 || len(escaped) != 0 {
		t.Fatalf("scope bypass via owner_id: %+v", escaped)
	}
	sum, _ := repo.CommissionSummary(ctx, CommissionFilter{ScopeOwner: "eve@comm.test"})
	if len(sum) != 1 || sum[0].OwnerID != "eve@comm.test" || sum[0].DealsWon != 2 {
		t.Fatalf("scoped all-time summary: %+v", sum)
	}
	// Status and period filters.
	approved, total, _ := repo.ListCommissions(ctx, CommissionFilter{Status: "approved"})
	if total != 1 || approved[0].ID != a1.ID {
		t.Fatalf("status filter: %+v", approved)
	}
	if _, _, err := repo.ListCommissions(ctx, CommissionFilter{Status: "bogus"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("bad status: %v", err)
	}
	if _, _, err := repo.ListCommissions(ctx, CommissionFilter{Period: "2026-13"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("bad period: %v", err)
	}
	jan, total, _ := repo.ListCommissions(ctx, CommissionFilter{Period: "2025-01"})
	if total != 1 || jan[0].ID != old.ID {
		t.Fatalf("period 2025-01: %+v", jan)
	}
}

// The hook shares the deal write's transaction: if the deal update rolls back,
// so does the accrual.
func TestIntegration_CommissionRollsBackWithTheDeal(t *testing.T) {
	pool := testPool(t)
	commissionReset(t, pool)
	ctx := context.Background()
	repo := New(pool)
	mustPlan(t, repo, map[string]any{"name": "All", "rate_pct": 10, "effective_from": "2020-01-01"})
	d := mustDeal(t, repo, "fay@comm.test", "USD", 100)

	boom := errors.New("boom")
	err := repo.WithinTx(ctx, func(ctx context.Context) error {
		if _, err := repo.PatchDeal(ctx, d.ID, map[string]any{"stage": "won"}); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("tx: %v", err)
	}
	if got := liveCommissions(t, repo, "fay@comm.test"); len(got) != 0 {
		t.Fatalf("accrual survived a rolled-back win: %+v", got)
	}
}
