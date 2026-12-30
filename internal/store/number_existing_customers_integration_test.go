package store

import (
	"context"
	"io/fs"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	crmDB "github.com/iag/crm/backend/db"
	"github.com/iag/crm/backend/internal/migrate"
)

// Runs migration 0031's own SQL on customers with and without a code, twice.
func TestIntegration_ExistingCustomersAreNumbered(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()
	if _, err := migrate.Up(ctx, pool, crmDB.Migrations()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	var sql []byte
	err = fs.WalkDir(crmDB.Migrations(), ".", func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Name() == "0031_number_existing_customers.sql" {
			sql, err = fs.ReadFile(crmDB.Migrations(), path)
		}
		return err
	})
	if err != nil || len(sql) == 0 {
		t.Fatalf("migration 0031 not found: %v", err)
	}

	// Everything happens in one transaction that is rolled back.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `
		UPDATE crm_accounts SET code = 'KEEP-' || id::text;
		INSERT INTO crm_accounts (id, code, name, account_type, created_at, updated_at) VALUES
		  (gen_random_uuid(), NULL, 'number me second', 'Export', '2026-11-18', '2026-11-18'),
		  (gen_random_uuid(), '  ', 'number me first', 'Export', '2026-11-17', '2026-11-17'),
		  (gen_random_uuid(), 'CRM-0007', 'has a number', 'Export', '2026-11-16', '2026-11-16'),
		  (gen_random_uuid(), 'CUS-9001', 'has another code', 'Export', '2026-11-16', '2026-11-16');
		INSERT INTO crm_accounts (id, name, account_type, created_at, updated_at)
		VALUES ('00000000-0000-4000-8000-0000000000aa', 'Unassigned (legacy migration)', 'Other', '2026-11-01', '2026-11-01')
		ON CONFLICT (id) DO UPDATE SET code = NULL`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	want := map[string]string{
		"number me first": "CRM-0008", "number me second": "CRM-0009",
		"has a number": "CRM-0007", "has another code": "CUS-9001",
		"Unassigned (legacy migration)": "",
	}
	for run := 1; run <= 2; run++ {
		if _, err := tx.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
		for name, code := range want {
			var got string
			if err := tx.QueryRow(ctx, `SELECT COALESCE(btrim(code), '') FROM crm_accounts WHERE name = $1`, name).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != code {
				t.Errorf("run %d: %s has %q, want %q", run, name, got, code)
			}
		}
	}
}
