package store

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
)

var (
	caseRefPattern = regexp.MustCompile(`^CASE-[0-9]{4,}$`)
	uuidPattern    = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
)

// Cases get CASE-#### numbers in series, also when created at the same time.
func TestIntegration_CasesAreNumberedInSeries(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	repo := New(pool)

	acct, err := repo.CreateAccount(ctx, AccountInput{Name: uniq("Case Number Ltd")})
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	var mu sync.Mutex
	var ids []string
	t.Cleanup(func() {
		for _, id := range ids {
			_, _ = pool.Exec(context.Background(), `DELETE FROM crm_tickets WHERE id = $1`, id)
		}
		_, _ = pool.Exec(context.Background(), `DELETE FROM crm_accounts WHERE id = $1`, acct.ID)
	})

	first, err := repo.CreateTicket(ctx, TicketInput{AccountID: acct.ID, Subject: "Late delivery"})
	if err != nil {
		t.Fatalf("create first case: %v", err)
	}
	ids = append(ids, first.ID)
	if !caseRefPattern.MatchString(first.Ref) {
		t.Fatalf("first ref = %q, want CASE-####", first.Ref)
	}
	got, err := repo.GetTicket(ctx, first.ID)
	if err != nil || got.Ref != first.Ref {
		t.Fatalf("read back ref = %q (%v), want %q", got.Ref, err, first.Ref)
	}

	var wg sync.WaitGroup
	refs := make(chan string, 6)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			tk, err := repo.CreateTicket(ctx, TicketInput{AccountID: acct.ID, Subject: fmt.Sprintf("Parallel %d", i)})
			if err != nil {
				t.Errorf("parallel create %d: %v", i, err)
				return
			}
			mu.Lock()
			ids = append(ids, tk.ID)
			mu.Unlock()
			refs <- tk.Ref
		}(i)
	}
	wg.Wait()
	close(refs)
	seen := map[string]bool{first.Ref: true}
	for r := range refs {
		if !caseRefPattern.MatchString(r) || seen[r] {
			t.Fatalf("parallel ref %q is malformed or repeated", r)
		}
		seen[r] = true
	}
}

// Audit labels are names and codes, never ids, and a missing record is "".
func TestIntegration_AuditLabelsNeverCarryIDs(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	repo := New(pool)

	name := uniq("Label Ltd")
	acct, err := repo.CreateAccount(ctx, AccountInput{Name: name})
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	q, err := repo.CreateQuote(ctx, QuoteInput{AccountID: acct.ID, Total: 10})
	if err != nil {
		t.Fatalf("create quote: %v", err)
	}
	tk, err := repo.CreateTicket(ctx, TicketInput{AccountID: acct.ID, Subject: "Broken bag"})
	if err != nil {
		t.Fatalf("create case: %v", err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM crm_tickets WHERE id = $1`, tk.ID)
		_, _ = pool.Exec(bg, `DELETE FROM crm_quotes WHERE id = $1`, q.ID)
		_, _ = pool.Exec(bg, `DELETE FROM crm_accounts WHERE id = $1`, acct.ID)
	})

	for _, c := range []struct{ entity, id, mustHave string }{
		{"account", acct.ID, name},
		{"quote", q.ID, q.Ref},
		{"ticket", tk.ID, tk.Ref},
	} {
		label := repo.AuditLabel(ctx, c.entity, c.id)
		if !strings.Contains(label, c.mustHave) || uuidPattern.MatchString(label) {
			t.Errorf("%s label = %q, want it to name %q and carry no id", c.entity, label, c.mustHave)
		}
		detail := AuditDetail(c.entity, label, "deleted")
		if uuidPattern.MatchString(detail) {
			t.Errorf("audit detail carries an id: %q", detail)
		}
	}
	if l := repo.AuditLabel(ctx, "deal", "00000000-0000-0000-0000-000000000000"); l != "" {
		t.Errorf("missing deal label = %q, want empty", l)
	}
	if d := AuditDetail("commission_plan", "", "deleted"); d != "deleted commission plan" {
		t.Errorf("unlabelled detail = %q", d)
	}
}
