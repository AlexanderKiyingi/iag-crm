package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/iag/crm/backend/internal/models"
)

func uniq(prefix string) string { return fmt.Sprintf("%s %d", prefix, time.Now().UnixNano()) }

// An account with contacts or quotes cannot be deleted (0017: ON DELETE
// RESTRICT). The refusal names what is left; once they are gone the delete
// goes through, and a second delete is not-found rather than a silent 204.
func TestIntegration_DeleteAccountNamesWhatStillReferencesIt(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	repo := New(pool)

	acct, err := repo.CreateAccount(ctx, AccountInput{Name: uniq("Delete Guard Ltd")})
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	var contactIDs []string
	for i := 0; i < 3; i++ {
		c, err := repo.CreateContact(ctx, ContactInput{
			Name: fmt.Sprintf("Guard %d", i), Email: fmt.Sprintf("guard%d-%d@example.com", i, time.Now().UnixNano()),
			AccountID: acct.ID,
		})
		if err != nil {
			t.Fatalf("create contact: %v", err)
		}
		contactIDs = append(contactIDs, c.ID)
	}
	q, err := repo.CreateQuote(ctx, QuoteInput{AccountID: acct.ID, Total: 100})
	if err != nil {
		t.Fatalf("create quote: %v", err)
	}

	err = repo.DeleteAccount(ctx, acct.ID)
	var ref *ReferencedError
	if !errors.As(err, &ref) {
		t.Fatalf("delete referenced account: got %v, want *ReferencedError", err)
	}
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("ReferencedError does not match ErrConflict")
	}
	if want := "This customer still has 3 contacts and 1 quote; move or delete them first"; ref.Message != want {
		t.Fatalf("message = %q, want %q", ref.Message, want)
	}
	if ref.Counts["contacts"] != 3 || ref.Counts["quotes"] != 1 || len(ref.Counts) != 2 {
		t.Fatalf("counts = %v", ref.Counts)
	}
	if _, err := repo.GetAccount(ctx, acct.ID); err != nil {
		t.Fatalf("refused delete removed the account: %v", err)
	}

	for _, id := range contactIDs {
		if err := repo.DeleteContact(ctx, id); err != nil {
			t.Fatalf("delete contact: %v", err)
		}
	}
	if err := repo.DeleteQuote(ctx, q.ID); err != nil {
		t.Fatalf("delete quote: %v", err)
	}
	if err := repo.DeleteAccount(ctx, acct.ID); err != nil {
		t.Fatalf("delete freed account: %v", err)
	}
	if _, err := repo.GetAccount(ctx, acct.ID); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("account still readable after delete: %v", err)
	}
	if err := repo.DeleteAccount(ctx, acct.ID); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("second delete: got %v, want ErrNoRows", err)
	}
	if err := repo.DeleteAccount(ctx, "not-a-uuid"); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("malformed id: got %v, want ErrNoRows", err)
	}
}

func TestAccountReferencedErrorWording(t *testing.T) {
	for _, c := range []struct {
		contacts, quotes, tickets int
		want                      string
	}{
		{1, 0, 0, "This customer still has 1 contact; move or delete them first"},
		{0, 2, 1, "This customer still has 2 quotes and 1 ticket; move or delete them first"},
		{1, 1, 2, "This customer still has 1 contact, 1 quote and 2 tickets; move or delete them first"},
	} {
		refs := accountRefs{Contacts: c.contacts, Quotes: c.quotes, Tickets: c.tickets}
		if got := accountReferencedError(refs).Message; got != c.want {
			t.Errorf("%d/%d/%d: got %q, want %q", c.contacts, c.quotes, c.tickets, got, c.want)
		}
	}
}

func countDealsNamed(t *testing.T, repo *Repository, name string) int {
	t.Helper()
	var n int
	if err := repo.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM crm_deals WHERE name = $1`, name).Scan(&n); err != nil {
		t.Fatalf("count deals: %v", err)
	}
	return n
}

// Converting a lead twice used to create a second deal. The second call is
// refused and points at the first deal.
func TestIntegration_ConvertLeadTwiceIsRefused(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	repo := New(pool)

	company := uniq("Twice Co")
	lead, err := repo.CreateLead(ctx, LeadInput{Name: "Twice", Company: company, Email: "twice@example.com"})
	if err != nil {
		t.Fatalf("create lead: %v", err)
	}
	deal, err := repo.ConvertLead(ctx, lead.ID, DealInput{})
	if err != nil {
		t.Fatalf("first convert: %v", err)
	}
	_, err = repo.ConvertLead(ctx, lead.ID, DealInput{})
	var conv *LeadConvertedError
	if !errors.As(err, &conv) || !errors.Is(err, ErrConflict) {
		t.Fatalf("second convert: got %v, want *LeadConvertedError", err)
	}
	if conv.DealID != deal.ID {
		t.Fatalf("refusal points at %q, want the first deal %q", conv.DealID, deal.ID)
	}
	if n := countDealsNamed(t, repo, company); n != 1 {
		t.Fatalf("%d deals after two converts, want 1", n)
	}
	if _, err := repo.ConvertLead(ctx, "not-a-uuid", DealInput{}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("malformed id: got %v, want ErrNoRows", err)
	}
}

// Two converts racing on the same lead: the row lock lets exactly one through.
func TestIntegration_ConcurrentConvertMakesOneDeal(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	repo := New(pool)

	company := uniq("Race Co")
	lead, err := repo.CreateLead(ctx, LeadInput{Name: "Race", Company: company, Email: "race@example.com"})
	if err != nil {
		t.Fatalf("create lead: %v", err)
	}
	const n = 4
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = repo.ConvertLead(ctx, lead.ID, DealInput{})
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, ErrConflict):
		default:
			t.Fatalf("unexpected convert error: %v", err)
		}
	}
	if ok != 1 {
		t.Fatalf("%d converts succeeded, want 1", ok)
	}
	if got := countDealsNamed(t, repo, company); got != 1 {
		t.Fatalf("%d deals, want 1", got)
	}
}

// PATCH /activities/:id must store every field create accepts.
func TestIntegration_PatchActivityPersistsEveryField(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	repo := New(pool)

	acct, err := repo.CreateAccount(ctx, AccountInput{Name: uniq("Activity Move Ltd")})
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	a, err := repo.CreateActivity(ctx, ActivityInput{Type: "call", Subject: "Intro call", Owner: "rep@example.com"})
	if err != nil {
		t.Fatalf("create activity: %v", err)
	}
	got, err := repo.PatchActivity(ctx, a.ID, map[string]any{
		"subject":     "Intro call (rescheduled)",
		"body":        "Talked pricing",
		"type":        "meeting",
		"status":      models.ActivityStatusDone,
		"occurred_at": "2026-12-01T09:30:00Z",
		"due_at":      "2026-12-05",
		"outlet_ref":  "OUT-9",
		"account_id":  acct.ID,
		"attrs":       map[string]any{"outcome": "Agreed trial", "completed_at": "2026-12-01T10:00:00Z"},
	})
	if err != nil {
		t.Fatalf("patch: %v", err)
	}
	// Read back off a fresh query, not the patch return.
	got, err = repo.GetActivity(ctx, a.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Subject != "Intro call (rescheduled)" || got.Body != "Talked pricing" || got.Type != "meeting" ||
		got.Status != "done" || got.OutletRef != "OUT-9" {
		t.Fatalf("text fields not stored: %+v", got)
	}
	if !got.OccurredAt.Equal(time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)) {
		t.Fatalf("occurred_at = %v", got.OccurredAt)
	}
	if got.DueAt == nil || !got.DueAt.Equal(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("due_at = %v", got.DueAt)
	}
	if got.AccountID != acct.ID || got.Account != acct.Name {
		t.Fatalf("account = %q/%q, want %q/%q", got.AccountID, got.Account, acct.ID, acct.Name)
	}
	if got.Attrs["outcome"] != "Agreed trial" || got.Attrs["completed_at"] != "2026-12-01T10:00:00Z" {
		t.Fatalf("attrs = %v", got.Attrs)
	}

	// Clearing: due_at "" and account_id "" detach; type null clears to "".
	got, err = repo.PatchActivity(ctx, a.ID, map[string]any{"due_at": "", "account_id": "", "type": nil})
	if err != nil {
		t.Fatalf("clearing patch: %v", err)
	}
	if got.DueAt != nil || got.AccountID != "" || got.Account != "" || got.Type != "" {
		t.Fatalf("not cleared: due=%v account=%q/%q type=%q", got.DueAt, got.AccountID, got.Account, got.Type)
	}

	for name, patch := range map[string]map[string]any{
		"blank subject":      {"subject": "  "},
		"null subject":       {"subject": nil},
		"blank occurred_at":  {"occurred_at": ""},
		"numeric body":       {"body": 12},
		"unknown account_id": {"account_id": "00000000-0000-0000-0000-000000000000"},
		"malformed account":  {"account_id": "nope"},
	} {
		if _, err := repo.PatchActivity(ctx, a.ID, patch); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s: got %v, want ErrInvalidInput", name, err)
		}
	}
	if _, err := repo.PatchActivity(ctx, "00000000-0000-0000-0000-000000000000", map[string]any{"subject": "x"}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("unknown id: got %v, want ErrNoRows", err)
	}
	if _, err := repo.PatchActivity(ctx, "not-a-uuid", map[string]any{}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("malformed id: got %v, want ErrNoRows", err)
	}
}
