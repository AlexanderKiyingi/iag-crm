package store

import (
	"context"
	"fmt"
	"io/fs"
	"regexp"
	"sync"
	"testing"

	crmDB "github.com/iag/crm/backend/db"
)

const refOwner = "refs@numbers.test"

func cleanRefRecords(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	pool := testPool(t)
	for _, q := range []string{
		`DELETE FROM crm_tickets WHERE owner = $1`,
		`DELETE FROM crm_deal_history WHERE deal_id IN (SELECT id FROM crm_deals WHERE owner = $1)`,
		`DELETE FROM crm_deals WHERE owner = $1`,
		`DELETE FROM crm_leads WHERE owner = $1`,
		`DELETE FROM crm_accounts WHERE owner = $1`,
	} {
		if _, err := pool.Exec(ctx, q, refOwner); err != nil {
			t.Fatalf("clean: %v", err)
		}
	}
}

func refNumber(t *testing.T, prefix, ref string) int {
	t.Helper()
	if !regexp.MustCompile(`^` + prefix + `-\d{4,}$`).MatchString(ref) {
		t.Fatalf("ref %q, want %s-####", ref, prefix)
	}
	var n int
	fmt.Sscanf(ref[len(prefix)+1:], "%d", &n)
	return n
}

// Deals, leads and tickets get the next DL- / LD- / TK- number on create, in
// sequence; concurrent creates never share one.
func TestIntegration_DealsLeadsTicketsAreNumbered(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	repo := New(pool)
	cleanRefRecords(t)
	t.Cleanup(func() { cleanRefRecords(t) })

	acct, err := repo.CreateAccount(ctx, AccountInput{Name: uniq("Ref Numbers Ltd"), Owner: refOwner})
	if err != nil {
		t.Fatalf("create account: %v", err)
	}

	d1, err := repo.CreateDeal(ctx, DealInput{Name: uniq("Ref deal"), AccountID: acct.ID, Owner: refOwner})
	if err != nil {
		t.Fatalf("create deal: %v", err)
	}
	d2, err := repo.CreateDeal(ctx, DealInput{Name: uniq("Ref deal"), AccountID: acct.ID, Owner: refOwner})
	if err != nil {
		t.Fatalf("create deal: %v", err)
	}
	if refNumber(t, "DL", d2.Ref) != refNumber(t, "DL", d1.Ref)+1 {
		t.Fatalf("deal refs %q then %q, want consecutive", d1.Ref, d2.Ref)
	}
	if got, _ := repo.GetDeal(ctx, d1.ID); got.Ref != d1.Ref {
		t.Fatalf("GetDeal ref = %q, want %q", got.Ref, d1.Ref)
	}

	l1, err := repo.CreateLead(ctx, LeadInput{Name: uniq("Ref lead"), Owner: refOwner})
	if err != nil {
		t.Fatalf("create lead: %v", err)
	}
	l2, err := repo.CreateLead(ctx, LeadInput{Name: uniq("Ref lead"), Owner: refOwner})
	if err != nil {
		t.Fatalf("create lead: %v", err)
	}
	if refNumber(t, "LD", l2.Ref) != refNumber(t, "LD", l1.Ref)+1 {
		t.Fatalf("lead refs %q then %q, want consecutive", l1.Ref, l2.Ref)
	}

	t1, err := repo.CreateTicket(ctx, TicketInput{AccountID: acct.ID, Subject: "Ref ticket", Owner: refOwner})
	if err != nil {
		t.Fatalf("create ticket: %v", err)
	}
	t2, err := repo.CreateTicket(ctx, TicketInput{AccountID: acct.ID, Subject: "Ref ticket", Owner: refOwner})
	if err != nil {
		t.Fatalf("create ticket: %v", err)
	}
	if refNumber(t, "TK", t2.Ref) != refNumber(t, "TK", t1.Ref)+1 {
		t.Fatalf("ticket refs %q then %q, want consecutive", t1.Ref, t2.Ref)
	}

	// Lookups find a deal or a lead by its number.
	for _, c := range []struct{ kind, ref, id string }{{"deals", d1.Ref, d1.ID}, {"leads", l1.Ref, l1.ID}} {
		items, err := repo.Lookups(ctx, c.kind, LookupOpts{Q: c.ref})
		if err != nil {
			t.Fatalf("lookup %s: %v", c.kind, err)
		}
		found := false
		for _, it := range items {
			if it.ID == c.id {
				found = true
			}
		}
		if !found {
			t.Errorf("lookup %s q=%s did not find %s", c.kind, c.ref, c.id)
		}
	}

	// Concurrent creates: deals run inside a transaction (deal history), so a
	// clash there exercises the savepoint retry; leads and tickets do not.
	const n = 6
	var (
		mu   sync.Mutex
		wg   sync.WaitGroup
		refs = map[string]bool{}
		errs []error
	)
	for i := 0; i < n; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			d, err := repo.CreateDeal(ctx, DealInput{Name: uniq("Ref race"), AccountID: acct.ID, Owner: refOwner})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
				return
			}
			refs[d.Ref] = true
		}()
		go func() {
			defer wg.Done()
			l, err := repo.CreateLead(ctx, LeadInput{Name: uniq("Ref race"), Owner: refOwner})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
				return
			}
			refs[l.Ref] = true
		}()
		go func() {
			defer wg.Done()
			tk, err := repo.CreateTicket(ctx, TicketInput{AccountID: acct.ID, Subject: "Ref race", Owner: refOwner})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
				return
			}
			refs[tk.Ref] = true
		}()
	}
	wg.Wait()
	if len(errs) > 0 {
		t.Fatalf("concurrent creates failed: %v", errs)
	}
	if len(refs) != 3*n {
		t.Fatalf("%d concurrent creates got %d distinct numbers", 3*n, len(refs))
	}
}

// Migration 0027 numbers rows that have none, in creation order, after the
// highest number already taken; re-running it changes nothing.
func TestIntegration_RefBackfillNumbersOldRows(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	repo := New(pool)
	cleanRefRecords(t)
	t.Cleanup(func() { cleanRefRecords(t) })

	body, err := fs.ReadFile(crmDB.Migrations(), "0027_readable_numbers.sql")
	if err != nil {
		t.Fatal(err)
	}
	acct, err := repo.CreateAccount(ctx, AccountInput{Name: uniq("Ref Backfill Ltd"), Owner: refOwner})
	if err != nil {
		t.Fatal(err)
	}
	// A numbered row already exists; old rows continue after it.
	newest, err := repo.CreateDeal(ctx, DealInput{Name: uniq("Ref newest"), AccountID: acct.ID, Owner: refOwner})
	if err != nil {
		t.Fatal(err)
	}

	// Three rows from before numbering, inserted out of creation order.
	ages := []int{2, 5, 3} // days ago
	type old struct{ table, prefix string }
	for _, tb := range []old{{"crm_deals", "DL"}, {"crm_leads", "LD"}, {"crm_tickets", "TK"}} {
		ids := make([]string, len(ages))
		for i, age := range ages {
			ids[i] = repo.NewID()
			q := `INSERT INTO crm_deals (id, name, account_id, account_name, stage, probability, owner, currency, amount, created_at, updated_at)
			      VALUES ($1,'Old deal',$2,'x','lead',10,$3,'USD',1, NOW() - make_interval(days => $4), NOW())`
			args := []any{ids[i], acct.ID, refOwner, age}
			switch tb.table {
			case "crm_leads":
				q = `INSERT INTO crm_leads (id, name, owner, created_at, updated_at)
				     VALUES ($1,'Old lead',$2, NOW() - make_interval(days => $3), NOW())`
				args = []any{ids[i], refOwner, age}
			case "crm_tickets":
				q = `INSERT INTO crm_tickets (id, account_id, account_name, subject, priority, status, owner, created_at, updated_at)
				     VALUES ($1,$2,'x','Old ticket','P2','open',$3, NOW() - make_interval(days => $4), NOW())`
			}
			if _, err := pool.Exec(ctx, q, args...); err != nil {
				t.Fatalf("seed %s: %v", tb.table, err)
			}
		}
		var maxBefore int
		if err := pool.QueryRow(ctx, `SELECT COALESCE(MAX(NULLIF(regexp_replace(ref, '[^0-9]', '', 'g'), '')::int), 0)
		                              FROM `+tb.table+` WHERE ref ~* $1`, "^"+tb.prefix+"-[0-9]+$").Scan(&maxBefore); err != nil {
			t.Fatal(err)
		}

		if _, err := pool.Exec(ctx, string(body)); err != nil {
			t.Fatalf("run 0027: %v", err)
		}

		got := map[string]int{}
		for _, id := range ids {
			var ref *string
			if err := pool.QueryRow(ctx, `SELECT ref FROM `+tb.table+` WHERE id = $1`, id).Scan(&ref); err != nil {
				t.Fatal(err)
			}
			if ref == nil {
				t.Fatalf("%s row %s was not numbered", tb.table, id)
			}
			got[id] = refNumber(t, tb.prefix, *ref)
			if got[id] <= maxBefore {
				t.Errorf("%s backfill %s does not continue after %d", tb.table, *ref, maxBefore)
			}
		}
		// Creation order: 5 days ago (ids[1]), then 3 (ids[2]), then 2 (ids[0]).
		if !(got[ids[1]] < got[ids[2]] && got[ids[2]] < got[ids[0]]) {
			t.Errorf("%s backfill not in creation order: %v (ages %v)", tb.table, got, ages)
		}

		// Running it again numbers nothing twice.
		if _, err := pool.Exec(ctx, string(body)); err != nil {
			t.Fatalf("re-run 0027: %v", err)
		}
		for _, id := range ids {
			var n int
			var ref string
			_ = pool.QueryRow(ctx, `SELECT ref FROM `+tb.table+` WHERE id = $1`, id).Scan(&ref)
			if n = refNumber(t, tb.prefix, ref); n != got[id] {
				t.Errorf("%s re-run renumbered %s: %d -> %d", tb.table, id, got[id], n)
			}
		}
	}
	if newest.Ref == "" {
		t.Fatal("deal created before the backfill has no number")
	}
}
