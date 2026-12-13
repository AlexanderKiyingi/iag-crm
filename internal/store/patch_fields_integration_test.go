package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// cleanAccounts empties crm_accounts and everything that references it
// (contacts, deals, quotes, tickets …): other tests leave rows behind, and a
// plain DELETE trips 0017's foreign keys.
func cleanAccounts(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `TRUNCATE crm_accounts CASCADE`); err != nil {
		t.Fatalf("clean accounts: %v", err)
	}
}

// Fields CreateQuote / CreateCampaign accepted and the PATCH handlers ignored:
// the edit returned 200 and the read-back still showed the old value. Each case
// writes through PATCH and reads the row back off a fresh query.

func TestIntegration_QuotePatchValidUntilAndDeal(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	cleanAccounts(t, pool)
	repo := New(pool)

	if _, err := repo.CreateAccount(ctx, AccountInput{Name: "Alpha Ltd"}); err != nil {
		t.Fatalf("create account: %v", err)
	}
	first, err := repo.CreateDeal(ctx, DealInput{Name: "First deal", Account: "Alpha Ltd"})
	if err != nil {
		t.Fatalf("create deal: %v", err)
	}
	second, err := repo.CreateDeal(ctx, DealInput{Name: "Second deal", Account: "Alpha Ltd"})
	if err != nil {
		t.Fatalf("create deal: %v", err)
	}
	q, err := repo.CreateQuote(ctx, QuoteInput{Account: "Alpha Ltd", Deal: "First deal"})
	if err != nil {
		t.Fatalf("create quote: %v", err)
	}
	if q.DealID != first.ID {
		t.Fatalf("create did not link the deal: %q", q.DealID)
	}

	if _, err := repo.PatchQuote(ctx, q.ID, map[string]any{
		"valid_until": "2026-12-31",
		"deal":        "Second deal",
	}); err != nil {
		t.Fatalf("patch: %v", err)
	}
	got, err := repo.GetQuote(ctx, q.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.ValidUntil == nil || !got.ValidUntil.Equal(time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("valid_until not patched: %v", got.ValidUntil)
	}
	if got.DealID != second.ID {
		t.Errorf("deal not re-pointed: got %q want %q", got.DealID, second.ID)
	}

	// The record clients fall back to the id when a name is missing; an edit
	// that re-sends it must keep the link, not clear it.
	if _, err := repo.PatchQuote(ctx, q.ID, map[string]any{"deal": second.ID}); err != nil {
		t.Fatalf("patch by id: %v", err)
	}
	if got, _ = repo.GetQuote(ctx, q.ID); got.DealID != second.ID {
		t.Errorf("deal sent as its id cleared the link: %q", got.DealID)
	}
	// A deal that does not exist is refused, not silently unlinked.
	if _, err := repo.PatchQuote(ctx, q.ID, map[string]any{"deal": "No such deal"}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("unknown deal: want ErrInvalidInput, got %v", err)
	}
	// Blank clears it on purpose.
	if _, err := repo.PatchQuote(ctx, q.ID, map[string]any{"deal": ""}); err != nil {
		t.Fatalf("clear deal: %v", err)
	}
	if got, _ = repo.GetQuote(ctx, q.ID); got.DealID != "" {
		t.Errorf("blank deal did not clear the link: %q", got.DealID)
	}
}

func TestIntegration_QuotePatchCannotSignOrSend(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	cleanAccounts(t, pool)
	repo := New(pool)
	if _, err := repo.CreateAccount(ctx, AccountInput{Name: "Alpha Ltd"}); err != nil {
		t.Fatalf("create account: %v", err)
	}
	q, err := repo.CreateQuote(ctx, QuoteInput{Account: "Alpha Ltd"})
	if err != nil {
		t.Fatalf("create quote: %v", err)
	}

	for _, status := range []string{"signed", "Sent"} {
		if _, err := repo.PatchQuote(ctx, q.ID, map[string]any{"status": status}); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("PATCH status=%s: want ErrInvalidInput, got %v", status, err)
		}
	}
	if got, _ := repo.GetQuote(ctx, q.ID); got.Status != "draft" {
		t.Fatalf("status moved to %q through PATCH", got.Status)
	}

	// An edit form re-sends the status the quote already has: that must pass.
	if _, err := pool.Exec(ctx, `UPDATE crm_quotes SET status = 'signed' WHERE id = $1`, q.ID); err != nil {
		t.Fatalf("mark signed: %v", err)
	}
	if _, err := repo.PatchQuote(ctx, q.ID, map[string]any{"status": "signed", "incoterms": "FOB"}); err != nil {
		t.Errorf("re-sending the current status was refused: %v", err)
	}
	// Other statuses still move freely.
	if _, err := repo.PatchQuote(ctx, q.ID, map[string]any{"status": "expired"}); err != nil {
		t.Errorf("expire: %v", err)
	}
}

func TestIntegration_CampaignPatchDatesAndBudget(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DELETE FROM crm_campaigns`); err != nil {
		t.Fatalf("clean: %v", err)
	}
	repo := New(pool)
	c, err := repo.CreateCampaign(ctx, CampaignInput{Name: "Launch", BudgetUSD: 500})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	if _, err := repo.PatchCampaign(ctx, c.ID, map[string]any{
		"starts_on": "2026-11-01",
		"ends_on":   "2026-11-30",
	}); err != nil {
		t.Fatalf("patch dates: %v", err)
	}
	got, err := repo.GetCampaign(ctx, c.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.StartsOn == nil || got.StartsOn.Format("2006-01-02") != "2026-11-01" {
		t.Errorf("starts_on not patched: %v", got.StartsOn)
	}
	if got.EndsOn == nil || got.EndsOn.Format("2006-01-02") != "2026-11-30" {
		t.Errorf("ends_on not patched: %v", got.EndsOn)
	}
	if got.BudgetUSD != 500 {
		t.Errorf("budget changed by a patch that did not send it: %v", got.BudgetUSD)
	}

	// A blank budget is how the form clears it.
	if _, err := repo.PatchCampaign(ctx, c.ID, map[string]any{"budget_usd": ""}); err != nil {
		t.Fatalf("clear budget: %v", err)
	}
	var budgetNull bool
	if err := pool.QueryRow(ctx, `SELECT budget_usd IS NULL FROM crm_campaigns WHERE id = $1`, c.ID).Scan(&budgetNull); err != nil {
		t.Fatalf("read budget: %v", err)
	}
	if !budgetNull {
		t.Errorf("blank budget did not clear it")
	}
}

// The runner claimed every due enrolment whatever its journey's status, so a
// draft journey's steps ran for anyone enrolled while it was being written.
func TestIntegration_RunnerClaimsOnlyActiveJourneys(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `TRUNCATE crm_journeys CASCADE`); err != nil {
		t.Fatalf("clean: %v", err)
	}
	repo := New(pool)
	j, err := repo.CreateJourney(ctx, map[string]any{"name": "Nurture"})
	if err != nil {
		t.Fatalf("create journey: %v", err)
	}
	id, _ := j["id"].(string)
	if _, err := repo.EnrollInJourney(ctx, id, EnrollInput{SubjectEmail: "a@example.com", SubjectName: "A"}); err != nil {
		t.Fatalf("enroll: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE crm_journey_enrollments SET next_run_at = NOW() - INTERVAL '1 minute'`); err != nil {
		t.Fatalf("make due: %v", err)
	}

	claimed, err := repo.ClaimDueEnrollments(ctx, 10)
	if err != nil {
		t.Fatalf("claim (draft): %v", err)
	}
	if len(claimed) != 0 {
		t.Fatalf("claimed %d enrolment(s) of a draft journey", len(claimed))
	}

	if err := repo.ActivateJourney(ctx, id); err != nil {
		t.Fatalf("activate: %v", err)
	}
	claimed, err = repo.ClaimDueEnrollments(ctx, 10)
	if err != nil {
		t.Fatalf("claim (active): %v", err)
	}
	if len(claimed) != 1 {
		t.Fatalf("active journey: claimed %d, want 1", len(claimed))
	}
}
