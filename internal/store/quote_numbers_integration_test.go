package store

import (
	"context"
	"fmt"
	"regexp"
	"sync"
	"testing"
)

var quoteRefPattern = regexp.MustCompile(`^QT-\d{4,}$`)

// A quote created without a number gets the next QT-####; one created with a
// number keeps it. Concurrent creates never share a number.
func TestIntegration_QuotesAreNumberedInSeries(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	repo := New(pool)

	acct, err := repo.CreateAccount(ctx, AccountInput{Name: uniq("Quote Number Ltd")})
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	var ids []string
	t.Cleanup(func() {
		for _, id := range ids {
			_, _ = pool.Exec(context.Background(), `DELETE FROM crm_quotes WHERE id = $1`, id)
		}
		_, _ = pool.Exec(context.Background(), `DELETE FROM crm_accounts WHERE id = $1`, acct.ID)
	})

	first, err := repo.CreateQuote(ctx, QuoteInput{AccountID: acct.ID, Total: 10})
	if err != nil {
		t.Fatalf("create first quote: %v", err)
	}
	ids = append(ids, first.ID)
	if !quoteRefPattern.MatchString(first.Ref) {
		t.Fatalf("first ref = %q, want QT-####", first.Ref)
	}
	second, err := repo.CreateQuote(ctx, QuoteInput{AccountID: acct.ID, Total: 20})
	if err != nil {
		t.Fatalf("create second quote: %v", err)
	}
	ids = append(ids, second.ID)
	var a, b int
	fmt.Sscanf(first.Ref, "QT-%d", &a)
	fmt.Sscanf(second.Ref, "QT-%d", &b)
	if b != a+1 {
		t.Fatalf("refs %q then %q, want consecutive", first.Ref, second.Ref)
	}

	own, err := repo.CreateQuote(ctx, QuoteInput{AccountID: acct.ID, Ref: uniq("CUSTOM"), Total: 5})
	if err != nil {
		t.Fatalf("create quote with its own ref: %v", err)
	}
	ids = append(ids, own.ID)
	if quoteRefPattern.MatchString(own.Ref) {
		t.Fatalf("a given ref was replaced: %q", own.Ref)
	}

	const n = 6
	var (
		mu   sync.Mutex
		wg   sync.WaitGroup
		refs = map[string]bool{}
		errs []error
	)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			q, err := repo.CreateQuote(ctx, QuoteInput{AccountID: acct.ID, Total: 1})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
				return
			}
			ids = append(ids, q.ID)
			refs[q.Ref] = true
		}()
	}
	wg.Wait()
	if len(errs) > 0 {
		t.Fatalf("concurrent creates failed: %v", errs)
	}
	if len(refs) != n {
		t.Fatalf("%d concurrent quotes got %d distinct numbers", n, len(refs))
	}
}
