package store

import (
	"context"
	"errors"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	crmDB "github.com/iag/crm/backend/db"
	"github.com/iag/crm/backend/internal/migrate"
)

func accountCodeRepo(t *testing.T) (*Repository, *pgxpool.Pool, context.Context) {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	if _, err := migrate.Up(ctx, pool, crmDB.Migrations()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	clean := func() {
		if _, err := pool.Exec(ctx, `DELETE FROM crm_accounts WHERE name LIKE 'Code test %'`); err != nil {
			t.Fatalf("clean: %v", err)
		}
	}
	clean()
	t.Cleanup(clean)
	return New(pool), pool, ctx
}

// Twelve customers saved at the same moment each get their own code.
func TestIntegration_AccountCodesNeverRepeat(t *testing.T) {
	repo, _, ctx := accountCodeRepo(t)
	const n = 12
	codes := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a, err := repo.CreateAccount(ctx, AccountInput{Name: "Code test same moment"})
			codes[i], errs[i] = a.Code, err
		}()
	}
	wg.Wait()
	shape := regexp.MustCompile(`^CRM-\d{4,}$`)
	seen := map[string]bool{}
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("save %d: %v", i, errs[i])
		}
		if !shape.MatchString(codes[i]) || seen[codes[i]] {
			t.Fatalf("code %q is repeated or has the wrong shape: %v", codes[i], codes)
		}
		seen[codes[i]] = true
	}
}

// Finance's CUS- codes and one very long typed code do not steer the series.
func TestIntegration_AccountCodeIgnoresOtherCodes(t *testing.T) {
	repo, _, ctx := accountCodeRepo(t)
	first, err := repo.CreateAccount(ctx, AccountInput{Name: "Code test first"})
	if err != nil {
		t.Fatal(err)
	}
	for _, typed := range []string{"CUS-987654", "CRM-99999999999999999999"} {
		if _, err := repo.CreateAccount(ctx, AccountInput{Name: "Code test typed", Code: typed}); err != nil {
			t.Fatalf("typed code %s: %v", typed, err)
		}
	}
	next, err := repo.CreateAccount(ctx, AccountInput{Name: "Code test next"})
	if err != nil {
		t.Fatalf("a long typed code stopped the numbering: %v", err)
	}
	if len(next.Code) != len(first.Code) || next.Code <= first.Code || !strings.HasPrefix(next.Code, "CRM-") {
		t.Fatalf("after %s came %s", first.Code, next.Code)
	}
}

func TestIntegration_AccountCodeTakenIsNamed(t *testing.T) {
	repo, _, ctx := accountCodeRepo(t)
	a, err := repo.CreateAccount(ctx, AccountInput{Name: "Code test one"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateAccount(ctx, AccountInput{Name: "Code test two", Code: a.Code}); !errors.Is(err, ErrAccountCodeTaken) {
		t.Fatalf("create with a taken code: %v", err)
	}
	b, err := repo.CreateAccount(ctx, AccountInput{Name: "Code test two"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.PatchAccount(ctx, b.ID, map[string]any{"code": a.Code}); !errors.Is(err, ErrAccountCodeTaken) {
		t.Fatalf("change to a taken code: %v", err)
	}
}
