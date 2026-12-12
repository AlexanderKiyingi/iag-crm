package store

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/iag/crm/backend/internal/models"
)

// Deal workspace fields, history, mark-lost, slippage and notification
// preferences against a real Postgres (TEST_DATABASE_URL).

const dwOwner = "rep@dealws.test"

func dwClean(t *testing.T, r *Repository) {
	t.Helper()
	ctx := context.Background()
	if _, err := r.pool.Exec(ctx, `DELETE FROM crm_deals WHERE owner LIKE '%@dealws.test'`); err != nil {
		t.Fatalf("clean: %v", err)
	}
	if _, err := r.pool.Exec(ctx, `DELETE FROM crm_notification_preferences WHERE user_key LIKE '%@dealws.test'`); err != nil {
		t.Fatalf("clean prefs: %v", err)
	}
}

func dwHistory(t *testing.T, r *Repository, id string) map[string][]models.DealHistoryEntry {
	t.Helper()
	rows, err := r.ListDealHistory(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]models.DealHistoryEntry{}
	for _, e := range rows {
		out[e.Field] = append(out[e.Field], e)
	}
	return out
}

func TestIntegration_DealWorkspaceFieldsAndHistory(t *testing.T) {
	pool := testPool(t)
	r := New(pool)
	dwClean(t, r)
	ctx := WithActor(context.Background(), "Rita Rep")

	close1 := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	d, err := r.CreateDeal(ctx, DealInput{
		Name: "Workspace deal", Owner: dwOwner, Stage: models.DealStageProposal, Currency: "USD",
		Amount: 999, CloseDate: &close1, NextStep: "Send samples",
		LineItems: []DealLineItemInput{
			{Product: "Arabica AA", Quantity: 10, UnitPrice: 250, DiscountPct: 10}, // 2250
			{Product: "Roasting", Quantity: 1, UnitPrice: 500},                     // 500
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.Amount != 2750 {
		t.Errorf("amount = %v, want 2750 (sum of line totals; client amount ignored)", d.Amount)
	}
	if len(d.LineItems) != 2 || d.LineItems[0].Total != 2250 || d.LineItems[0].ID == "" {
		t.Errorf("line items = %+v", d.LineItems)
	}
	if d.ForecastCategory != models.ForecastBestCase || d.ForecastCategorySet {
		t.Errorf("forecast = %s set=%v, want derived best_case (proposal 58%%)", d.ForecastCategory, d.ForecastCategorySet)
	}
	if d.NextStep == nil || *d.NextStep != "Send samples" || d.NextStepDue != nil || d.LostReason != nil || d.WonAt != nil || d.ClosedAt != nil {
		t.Errorf("fields: %+v", d)
	}
	h := dwHistory(t, r, d.ID)
	for _, f := range []string{"stage", "amount", "currency", "close_date", "probability", "forecast_category", "owner"} {
		if len(h[f]) != 1 || h[f][0].From != nil || h[f][0].ChangedBy != "Rita Rep" {
			t.Errorf("create history %s = %+v", f, h[f])
		}
	}
	if h["close_date"][0].To != "2026-11-20" || h["amount"][0].To != 2750.0 {
		t.Errorf("create values: close %v amount %v", h["close_date"][0].To, h["amount"][0].To)
	}

	// PATCH: a client amount is ignored while line items exist; forecast set;
	// next_step_due set; close date moved.
	d, err = r.PatchDeal(ctx, d.ID, map[string]any{
		"amount": 1.0, "forecast_category": "commit", "next_step_due": "2026-10-01", "close_date": "2026-12-15",
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.Amount != 2750 || d.ForecastCategory != "commit" || !d.ForecastCategorySet ||
		d.NextStepDue == nil || *d.NextStepDue != "2026-10-01" {
		t.Errorf("after patch: amount %v forecast %s/%v due %v", d.Amount, d.ForecastCategory, d.ForecastCategorySet, d.NextStepDue)
	}
	h = dwHistory(t, r, d.ID)
	if len(h["amount"]) != 1 {
		t.Errorf("amount history after ignored amount = %+v", h["amount"])
	}
	if len(h["close_date"]) != 2 || h["close_date"][0].From != "2026-11-20" || h["close_date"][0].To != "2026-12-15" {
		t.Errorf("close_date history = %+v", h["close_date"])
	}
	if len(h["forecast_category"]) != 2 || h["forecast_category"][0].From != "best_case" || h["forecast_category"][0].To != "commit" {
		t.Errorf("forecast history = %+v", h["forecast_category"])
	}

	// New line items replace the amount; clearing forecast/next_step goes back
	// to derived / null.
	d, err = r.PatchDeal(ctx, d.ID, map[string]any{
		"line_items":        []any{map[string]any{"product": "Robusta", "quantity": 2.0, "unit_price": 100.0}},
		"forecast_category": nil, "next_step": "",
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.Amount != 200 || len(d.LineItems) != 1 || d.ForecastCategorySet || d.ForecastCategory != models.ForecastBestCase || d.NextStep != nil {
		t.Errorf("after line items patch: %+v", d)
	}
	// Clearing line items lets a client amount through again.
	d, err = r.PatchDeal(ctx, d.ID, map[string]any{"line_items": []any{}, "amount": 321.0})
	if err != nil {
		t.Fatal(err)
	}
	if d.Amount != 321 || len(d.LineItems) != 0 || d.LineItems == nil {
		t.Errorf("after clearing items: amount %v items %v", d.Amount, d.LineItems)
	}

	// An empty PATCH writes nothing.
	before := len(mustHistory(t, r, d.ID))
	if _, err := r.PatchDeal(ctx, d.ID, map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if after := len(mustHistory(t, r, d.ID)); after != before {
		t.Errorf("empty patch wrote %d history rows", after-before)
	}

	// Newest first.
	rows := mustHistory(t, r, d.ID)
	for i := 1; i < len(rows); i++ {
		if rows[i].ChangedAt.After(rows[i-1].ChangedAt) {
			t.Fatalf("history not newest first at %d", i)
		}
	}
}

func mustHistory(t *testing.T, r *Repository, id string) []models.DealHistoryEntry {
	t.Helper()
	rows, err := r.ListDealHistory(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestIntegration_DealWonAtAndMarkLost(t *testing.T) {
	pool := testPool(t)
	r := New(pool)
	dwClean(t, r)
	ctx := context.Background()

	// Created already won: won_at is set.
	w, err := r.CreateDeal(ctx, DealInput{Name: "Born won", Owner: dwOwner, Stage: models.DealStageWon, Amount: 10})
	if err != nil {
		t.Fatal(err)
	}
	if w.WonAt == nil || w.ClosedAt == nil || !w.ClosedAt.Equal(*w.WonAt) || w.ForecastCategory != models.ForecastClosed {
		t.Fatalf("created won: won_at %v closed_at %v forecast %s", w.WonAt, w.ClosedAt, w.ForecastCategory)
	}
	first := *w.WonAt
	time.Sleep(20 * time.Millisecond)
	// SetDealStage(won) again must not move won_at.
	w, err = r.SetDealStage(ctx, w.ID, models.DealStageWon)
	if err != nil {
		t.Fatal(err)
	}
	if w.WonAt == nil || !w.WonAt.Equal(first) {
		t.Errorf("won_at moved on repeated won: %v -> %v", first, w.WonAt)
	}
	if n := len(dwHistory(t, r, w.ID)["stage"]); n != 1 {
		t.Errorf("repeated won wrote %d stage rows, want only the create row", n)
	}

	// Mark lost: stage, reason, lost_at; won_at cleared; history row.
	d, err := r.CreateDeal(ctx, DealInput{Name: "To lose", Owner: dwOwner, Stage: models.DealStageNegotiation, Amount: 40})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.MarkDealLost(ctx, d.ID, "   "); err == nil {
		t.Error("blank reason accepted")
	}
	d, err = r.MarkDealLost(WithActor(ctx, "Manny Manager"), d.ID, "Price too high")
	if err != nil {
		t.Fatal(err)
	}
	if d.Stage != models.DealStageLost || d.LostReason == nil || *d.LostReason != "Price too high" ||
		d.LostAt == nil || d.ClosedAt == nil || d.WonAt != nil || d.ForecastCategory != models.ForecastClosed {
		t.Fatalf("lost deal: %+v", d)
	}
	st := dwHistory(t, r, d.ID)["stage"]
	if len(st) != 2 || st[0].From != "negotiation" || st[0].To != "lost" || st[0].ChangedBy != "Manny Manager" {
		t.Errorf("stage history = %+v", st)
	}
	lostAt := *d.LostAt
	time.Sleep(20 * time.Millisecond)
	d, err = r.MarkDealLost(ctx, d.ID, "Went with a competitor")
	if err != nil {
		t.Fatal(err)
	}
	if !d.LostAt.Equal(lostAt) || *d.LostReason != "Went with a competitor" {
		t.Errorf("re-lost: lost_at %v -> %v, reason %v", lostAt, d.LostAt, d.LostReason)
	}
	// Reopen drops the reason and both close stamps.
	d, err = r.SetDealStage(ctx, d.ID, models.DealStageProposal)
	if err != nil {
		t.Fatal(err)
	}
	if d.LostReason != nil || d.LostAt != nil || d.ClosedAt != nil {
		t.Errorf("reopened: reason %v lost_at %v closed_at %v", d.LostReason, d.LostAt, d.ClosedAt)
	}
	// Unknown deal.
	if _, err := r.MarkDealLost(ctx, "00000000-0000-0000-0000-00000000dead", "x"); err == nil {
		t.Error("unknown deal marked lost")
	}
}

// The waterfall over a past quarter, with history rows placed by hand.
func TestIntegration_DealSlippage(t *testing.T) {
	pool := testPool(t)
	r := New(pool)
	dwClean(t, r)
	ctx := context.Background()
	at := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 12, 0, 0, 0, time.UTC) }

	mk := func(name, stage, cur string, amount float64, closeDate string, created time.Time, wonAt, lostAt *time.Time) string {
		t.Helper()
		id := r.NewID()
		if _, err := pool.Exec(ctx, `
			INSERT INTO crm_deals (id, name, stage, owner, currency, amount, close_date, created_at, updated_at, won_at, lost_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7::date, $8, $8, $9, $10)`,
			id, name, stage, dwOwner, cur, amount, closeDate, created, wonAt, lostAt); err != nil {
			t.Fatal(err)
		}
		return id
	}
	hist := func(id, field string, from, to any, when time.Time) {
		t.Helper()
		var fromJSON any
		if from != nil {
			fromJSON = jsonOf(from)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO crm_deal_history (id, deal_id, field, from_value, to_value, changed_by, changed_at)
			VALUES ($1, $2, $3, $4::jsonb, $5::jsonb, 'test', $6)`,
			r.NewID(), id, field, fromJSON, jsonOf(to), when); err != nil {
			t.Fatal(err)
		}
	}

	// A: open all quarter, closing in it: starting + ending.
	mk("A", "proposal", "USD", 100, "2025-02-01", at(2024, 12, 1), nil, nil)
	// B: slipped from March to May.
	b := mk("B", "proposal", "USD", 200, "2025-05-01", at(2024, 12, 1), nil, nil)
	hist(b, "close_date", "2025-03-01", "2025-05-01", at(2025, 2, 10))
	// C: pulled in from June.
	c := mk("C", "negotiation", "USD", 300, "2025-03-15", at(2024, 12, 1), nil, nil)
	hist(c, "close_date", "2025-06-01", "2025-03-15", at(2025, 1, 20))
	// D: created in the quarter (with creation rows), then won.
	won := at(2025, 3, 1)
	dd := mk("D", "won", "USD", 400, "2025-03-20", at(2025, 1, 10), &won, nil)
	hist(dd, "stage", nil, "lead", at(2025, 1, 10))
	hist(dd, "close_date", nil, "2025-03-20", at(2025, 1, 10))
	hist(dd, "amount", nil, 400, at(2025, 1, 10))
	hist(dd, "stage", "lead", "won", won)
	// E: no history (pre-0023), lost inside the quarter.
	lost := at(2025, 2, 20)
	mk("E", "lost", "USD", 500, "2025-02-15", at(2024, 11, 1), nil, &lost)
	// F: UGX, open, closing in the quarter.
	mk("F", "lead", "UGX", 1_000_000, "2025-01-31", at(2024, 12, 1), nil, nil)
	// G: irrelevant — closes next quarter, never moved.
	mk("G", "lead", "USD", 999, "2025-05-05", at(2024, 12, 1), nil, nil)
	// H: created after the quarter ended — not in a past quarter's report.
	mk("H", "lead", "USD", 77, "2025-03-10", at(2025, 4, 10), nil, nil)

	rep, err := r.DealSlippage(ctx, "2025-Q1", at(2025, 6, 1), dwOwner, "")
	if err != nil {
		t.Fatal(err)
	}
	if rep.PeriodStart != "2025-01-01" || rep.PeriodEnd != "2025-03-31" ||
		!rep.AsOf.Equal(time.Date(2025, 4, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("window: %+v", rep)
	}
	byCur := map[string]SlippageRow{}
	for _, row := range rep.Rows {
		byCur[row.Currency] = row
	}
	usd := byCur["USD"]
	want := SlippageRow{Currency: "USD",
		Starting: 800, StartingCount: 3, // A, B, E
		Added: 400, AddedCount: 1, // D
		PulledIn: 300, PulledInCount: 1, // C
		SlippedOut: 200, SlippedOutCount: 1, // B
		Won: 400, WonCount: 1, // D
		Lost: 500, LostCount: 1, // E
		Ending: 400, EndingCount: 2, // A, C
	}
	if usd != want {
		t.Errorf("USD row\n got %+v\nwant %+v", usd, want)
	}
	if ugx := byCur["UGX"]; ugx.StartingCount != 1 || ugx.Ending != 1_000_000 {
		t.Errorf("UGX row = %+v", ugx)
	}

	// Scope narrows to nothing for another rep.
	rep, err = r.DealSlippage(ctx, "2025-Q1", at(2025, 6, 1), "", "someone@else.test")
	if err != nil || len(rep.Rows) != 0 {
		t.Errorf("scoped: %+v %v", rep.Rows, err)
	}
	if _, err := r.DealSlippage(ctx, "2025-13", time.Now(), "", ""); err == nil {
		t.Error("bad period accepted")
	}
}

func TestIntegration_DealSlippageFollowsLiveWrites(t *testing.T) {
	pool := testPool(t)
	r := New(pool)
	dwClean(t, r)
	ctx := context.Background()
	now := time.Now().UTC()
	q := CurrentQuarter(now)
	start, end, _ := ParseQuarter(q)
	inside := start.AddDate(0, 0, 1)
	later := end.AddDate(0, 1, 0)

	// Created now, closing inside: added + ending. Then slipped: slipped_out.
	d, err := r.CreateDeal(ctx, DealInput{Name: "Live", Owner: dwOwner, Stage: models.DealStageLead, Amount: 10, CloseDate: &inside})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := r.DealSlippage(ctx, q, time.Now().Add(time.Second), dwOwner, "")
	if err != nil || len(rep.Rows) != 1 || rep.Rows[0].AddedCount != 1 || rep.Rows[0].EndingCount != 1 {
		t.Fatalf("after create: %+v %v", rep.Rows, err)
	}
	if _, err := r.PatchDeal(ctx, d.ID, map[string]any{"close_date": later.Format("2006-01-02")}); err != nil {
		t.Fatal(err)
	}
	rep, err = r.DealSlippage(ctx, q, time.Now().Add(time.Second), dwOwner, "")
	if err != nil || len(rep.Rows) != 1 || rep.Rows[0].SlippedOutCount != 1 || rep.Rows[0].EndingCount != 0 {
		t.Fatalf("after slip: %+v %v", rep.Rows, err)
	}
}

func TestIntegration_NotificationPreferences(t *testing.T) {
	pool := testPool(t)
	r := New(pool)
	dwClean(t, r)
	ctx := context.Background()
	key := "me@dealws.test"

	p, err := r.GetNotificationPreferences(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range NotificationEvents {
		if p.Events[e] != DefaultNotificationChannels {
			t.Errorf("default %s = %+v", e, p.Events[e])
		}
	}
	in, _ := ParseNotificationPreferences([]byte(`{"events":{"deal_won":{"email":true},"mention":{"in_app":false}}}`))
	if _, err := r.PutNotificationPreferences(ctx, key, in); err != nil {
		t.Fatal(err)
	}
	p, err = r.GetNotificationPreferences(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Events["deal_won"].Email || p.Events["mention"].InApp || !p.Events["deal_lost"].InApp {
		t.Errorf("stored = %+v", p.Events)
	}
	other, _ := r.GetNotificationPreferences(ctx, "other@dealws.test")
	if other.Events["deal_won"].Email {
		t.Error("preferences leaked across users")
	}
}

func jsonOf(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// POST /deals/:id/lost runs through SetDealStage, so the commission hook
// reverses a live accrual exactly as a stage change to lost does.
func TestIntegration_MarkLostReversesCommission(t *testing.T) {
	pool := testPool(t)
	r := New(pool)
	dwClean(t, r)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DELETE FROM crm_commissions WHERE owner_id LIKE '%@dealws.test'`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM crm_commission_plans WHERE owner_id LIKE '%@dealws.test'`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CreateCommissionPlan(ctx, map[string]any{
		"name": "dealws plan", "rate_pct": 5.0, "owner_id": dwOwner, "effective_from": "2020-01-01",
	}); err != nil {
		t.Fatal(err)
	}
	d, err := r.CreateDeal(ctx, DealInput{Name: "Won then lost", Owner: dwOwner, Stage: models.DealStageWon, Amount: 1000})
	if err != nil {
		t.Fatal(err)
	}
	list, _, err := r.ListCommissions(ctx, CommissionFilter{OwnerID: dwOwner})
	if err != nil || len(list) != 1 || list[0].Status != CommissionAccrued {
		t.Fatalf("accrual after create-as-won: %+v %v", list, err)
	}
	if _, err := r.MarkDealLost(ctx, d.ID, "Customer cancelled"); err != nil {
		t.Fatal(err)
	}
	list, _, err = r.ListCommissions(ctx, CommissionFilter{OwnerID: dwOwner})
	if err != nil || len(list) != 1 || list[0].Status != CommissionReversed {
		t.Fatalf("accrual after lost: %+v %v", list, err)
	}
}
