package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type closeDates struct {
	wonAt, lostAt *time.Time
	prob          int
}

func dealCloseDates(t *testing.T, pool *pgxpool.Pool, id string) closeDates {
	t.Helper()
	var d closeDates
	if err := pool.QueryRow(context.Background(),
		`SELECT won_at, lost_at, probability FROM crm_deals WHERE id = $1`, id,
	).Scan(&d.wonAt, &d.lostAt, &d.prob); err != nil {
		t.Fatalf("read close dates: %v", err)
	}
	return d
}

func cleanDeals(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `TRUNCATE crm_accounts, crm_deals CASCADE`); err != nil {
		t.Fatalf("clean: %v", err)
	}
}

// SetDealStage stamped won_at/lost_at on the way in and never cleared them, and
// lost fell through to the 20% default probability.
func TestIntegration_DealStageTransitionsKeepCloseDatesHonest(t *testing.T) {
	pool := testPool(t)
	cleanDeals(t, pool)
	ctx := context.Background()
	repo := New(pool)
	deal, err := repo.CreateDeal(ctx, DealInput{Name: "Stage walk", Stage: "negotiation", Amount: 1000})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	// won: won_at set, probability 100
	if _, err := repo.SetDealStage(ctx, deal.ID, "won"); err != nil {
		t.Fatalf("won: %v", err)
	}
	first := dealCloseDates(t, pool, deal.ID)
	if first.wonAt == nil || first.lostAt != nil || first.prob != 100 {
		t.Fatalf("after won: %+v", first)
	}

	// repeated won keeps the original close date
	time.Sleep(20 * time.Millisecond)
	if _, err := repo.SetDealStage(ctx, deal.ID, "won"); err != nil {
		t.Fatalf("won again: %v", err)
	}
	if _, err := repo.PatchDeal(ctx, deal.ID, map[string]any{"stage": "won", "notes": "re-saved"}); err != nil {
		t.Fatalf("patch won again: %v", err)
	}
	if again := dealCloseDates(t, pool, deal.ID); again.wonAt == nil || !again.wonAt.Equal(*first.wonAt) {
		t.Fatalf("repeated won moved won_at: %v -> %v", first.wonAt, again.wonAt)
	}

	// won -> open clears both, stage default probability
	if _, err := repo.SetDealStage(ctx, deal.ID, "negotiation"); err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if d := dealCloseDates(t, pool, deal.ID); d.wonAt != nil || d.lostAt != nil || d.prob != 75 {
		t.Fatalf("after reopen: %+v", d)
	}

	// won -> lost: lost_at set, won_at cleared, probability 0
	if _, err := repo.SetDealStage(ctx, deal.ID, "won"); err != nil {
		t.Fatalf("won (2): %v", err)
	}
	if _, err := repo.SetDealStage(ctx, deal.ID, "lost"); err != nil {
		t.Fatalf("lost: %v", err)
	}
	if d := dealCloseDates(t, pool, deal.ID); d.wonAt != nil || d.lostAt == nil || d.prob != 0 {
		t.Fatalf("after won->lost: %+v", d)
	}

	// The PATCH path follows the same rules.
	if _, err := repo.PatchDeal(ctx, deal.ID, map[string]any{"stage": "won"}); err != nil {
		t.Fatalf("patch won: %v", err)
	}
	if d := dealCloseDates(t, pool, deal.ID); d.wonAt == nil || d.lostAt != nil || d.prob != 100 {
		t.Fatalf("after patch lost->won: %+v", d)
	}
	if _, err := repo.PatchDeal(ctx, deal.ID, map[string]any{"stage": "lost", "probability": float64(60)}); err != nil {
		t.Fatalf("patch lost: %v", err)
	}
	if d := dealCloseDates(t, pool, deal.ID); d.wonAt != nil || d.lostAt == nil || d.prob != 0 {
		t.Fatalf("after patch won->lost (lost forces 0): %+v", d)
	}
	if _, err := repo.PatchDeal(ctx, deal.ID, map[string]any{"stage": "proposal", "probability": float64(40)}); err != nil {
		t.Fatalf("patch reopen: %v", err)
	}
	if d := dealCloseDates(t, pool, deal.ID); d.wonAt != nil || d.lostAt != nil || d.prob != 40 {
		t.Fatalf("after patch lost->proposal with explicit probability: %+v", d)
	}
	// Re-saving the same open stage keeps a hand-set probability.
	if _, err := repo.PatchDeal(ctx, deal.ID, map[string]any{"stage": "proposal"}); err != nil {
		t.Fatalf("patch same stage: %v", err)
	}
	if d := dealCloseDates(t, pool, deal.ID); d.prob != 40 {
		t.Fatalf("same-stage re-save reset probability to %d", d.prob)
	}
}

// A won deal with a booked finance receivable cannot be silently reopened.
func TestIntegration_WonDealWithReceivableRefusesReopen(t *testing.T) {
	pool := testPool(t)
	cleanDeals(t, pool)
	ctx := context.Background()
	repo := New(pool)
	deal, err := repo.CreateDeal(ctx, DealInput{Name: "Booked", Stage: "negotiation", Amount: 500})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := repo.SetDealStage(ctx, deal.ID, "won"); err != nil {
		t.Fatalf("won: %v", err)
	}
	if err := repo.SetDealFinanceARRef(ctx, deal.ID, "AR-123"); err != nil {
		t.Fatalf("ar ref: %v", err)
	}
	if _, err := repo.SetDealStage(ctx, deal.ID, "qualified"); !errors.Is(err, ErrDealARBooked) {
		t.Fatalf("reopen via stage: err=%v, want ErrDealARBooked", err)
	}
	if _, err := repo.PatchDeal(ctx, deal.ID, map[string]any{"stage": "lost"}); !errors.Is(err, ErrDealARBooked) {
		t.Fatalf("lose via patch: err=%v, want ErrDealARBooked", err)
	}
	// POST /deals/:id/lost (MarkDealLost, from main's deal workspace) goes
	// through SetDealStage and is refused the same way.
	if _, err := repo.MarkDealLost(ctx, deal.ID, "price"); !errors.Is(err, ErrDealARBooked) {
		t.Fatalf("lose via MarkDealLost: err=%v, want ErrDealARBooked", err)
	}
	// A refused move rolls back with the history write: the only stage row is
	// the negotiation -> won one.
	hist, err := repo.ListDealHistory(ctx, deal.ID)
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	stageRows := 0
	for _, h := range hist {
		if h.Field == "stage" {
			stageRows++
		}
	}
	if stageRows != 2 { // creation (to negotiation) + won
		t.Fatalf("stage history rows = %d, want 2: %+v", stageRows, hist)
	}
	if _, err := repo.PatchDeal(ctx, deal.ID, map[string]any{"stage": "won", "notes": "still won"}); err != nil {
		t.Fatalf("re-saving a won deal must still work: %v", err)
	}
	if got, _ := repo.GetDeal(ctx, deal.ID); got.Stage != "won" {
		t.Fatalf("stage changed to %q", got.Stage)
	}
}

// The board's per-column totals cover every deal, not the 100 shown; scope is
// ANDed with ?owner=.
func TestIntegration_PipelineBoardScopedTotals(t *testing.T) {
	pool := testPool(t)
	cleanDeals(t, pool)
	ctx := context.Background()
	repo := New(pool)
	for i := 0; i < PipelineBoardCap+5; i++ {
		if _, err := repo.CreateDeal(ctx, DealInput{Name: fmt.Sprintf("A%03d", i), Stage: "lead", Owner: "alice@iag.test", Amount: 10}); err != nil {
			t.Fatalf("create: %v", err)
		}
	}
	for i := 0; i < 2; i++ {
		if _, err := repo.CreateDeal(ctx, DealInput{Name: fmt.Sprintf("B%d", i), Stage: "lead", Owner: "bob@iag.test", Amount: 1000}); err != nil {
			t.Fatalf("create: %v", err)
		}
	}

	cols, err := repo.PipelineBoard(ctx, "", "alice@iag.test")
	if err != nil {
		t.Fatalf("board: %v", err)
	}
	lead := cols[0]
	if lead.Stage != "lead" || lead.Count != PipelineBoardCap+5 || lead.Shown != PipelineBoardCap || !lead.Truncated {
		t.Fatalf("lead column: stage=%s count=%d shown=%d truncated=%v", lead.Stage, lead.Count, lead.Shown, lead.Truncated)
	}
	if lead.Amount != float64(10*(PipelineBoardCap+5)) {
		t.Fatalf("lead amount = %v, want %v", lead.Amount, 10*(PipelineBoardCap+5))
	}
	for _, d := range lead.Deals {
		if d.Owner != "alice@iag.test" {
			t.Fatalf("scoped board leaked %s's deal", d.Owner)
		}
	}
	// ?owner= cannot widen the scope.
	cols, err = repo.PipelineBoard(ctx, "bob@iag.test", "alice@iag.test")
	if err != nil {
		t.Fatalf("board: %v", err)
	}
	if cols[0].Count != 0 || len(cols[0].Deals) != 0 {
		t.Fatalf("owner=bob under alice's scope returned %d deals", cols[0].Count)
	}
	// Unscoped: everything, and ?owner= filters.
	cols, _ = repo.PipelineBoard(ctx, "bob@iag.test", "")
	if cols[0].Count != 2 || cols[0].Truncated || cols[0].Amount != 2000 {
		t.Fatalf("unscoped owner=bob: %+v", cols[0])
	}
	sum, err := repo.PipelineSummary(ctx, "bob@iag.test")
	if err != nil || sum["deal_count"] != 2 {
		t.Fatalf("scoped summary: %v %v", sum, err)
	}
}

// Budget plans: every create field is patchable, channels merge, and a
// published plan's finance figures are locked unless reopened.
func TestIntegration_BudgetPlanPatchAndPublishLock(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `TRUNCATE crm_budget_plans`); err != nil {
		t.Fatalf("clean: %v", err)
	}
	repo := New(pool)
	if _, err := repo.CreateBudgetPlan(ctx, map[string]any{"name": "Bad", "quarter": "next quarter"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("bad quarter on create: %v", err)
	}
	created, err := repo.CreateBudgetPlan(ctx, map[string]any{
		"name": "Q1", "quarter": "2027-Q1",
		"channels": map[string]any{"email": float64(100), "web": float64(50)},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	id := created["id"].(string)

	row, err := repo.PatchBudgetPlan(ctx, id, map[string]any{
		"channels":   map[string]any{"email": float64(200)},
		"mql_target": float64(30), "sql_target": float64(12), "won_target": 1000.5,
	})
	if err != nil {
		t.Fatalf("patch: %v", err)
	}
	ch := row["channels"].(map[string]any)
	if ch["email"] != float64(200) || ch["web"] != float64(50) {
		t.Fatalf("channels not merged: %v", ch)
	}
	if row["mql_target"] != float64(30) || row["sql_target"] != float64(12) || row["won_target"] != 1000.5 {
		t.Fatalf("targets: %v", row)
	}
	if _, err := repo.PatchBudgetPlan(ctx, id, map[string]any{"quarter": "soon"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("bad quarter: %v", err)
	}
	if _, err := repo.PatchBudgetPlan(ctx, id, map[string]any{"channels": map[string]any{"email": "lots"}}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("non-numeric channel: %v", err)
	}

	if err := repo.MarkBudgetPlanPublished(ctx, id, "ref-1"); err != nil {
		t.Fatalf("mark published: %v", err)
	}
	if _, err := repo.PatchBudgetPlan(ctx, id, map[string]any{"channels": map[string]any{"web": float64(1)}}); !errors.Is(err, ErrConflict) {
		t.Fatalf("published amounts edit: err=%v, want ErrConflict", err)
	}
	if row, err = repo.PatchBudgetPlan(ctx, id, map[string]any{"name": "Q1 renamed"}); err != nil || row["published_at"] == nil {
		t.Fatalf("rename of published plan: %v %v", row, err)
	}
	row, err = repo.PatchBudgetPlan(ctx, id, map[string]any{"channels": map[string]any{"web": float64(1)}, "reopen": true})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if row["published_at"] != nil || row["publish_ref"] != nil || row["channels"].(map[string]any)["web"] != float64(1) {
		t.Fatalf("after reopen: %v", row)
	}
	if err := repo.MarkBudgetPlanPublished(ctx, "00000000-0000-0000-0000-000000000000", "x"); err == nil {
		t.Fatalf("publishing an unknown plan succeeded")
	}
}
