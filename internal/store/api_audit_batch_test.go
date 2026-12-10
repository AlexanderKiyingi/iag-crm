package store

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	crmDB "github.com/iag/crm/backend/db"
	"github.com/iag/crm/backend/internal/migrate"
)

// Rows queued by LogAPIRequest reach crm_api_audit by CloseAudit at the
// latest, stamped with the request time rather than the flush time.
//
// Needs a database: TEST_DATABASE_URL=... go test ./internal/store
func TestLogAPIRequestIsBatchedAndFlushedOnClose(t *testing.T) {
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

	marker := "/__audit_batch_probe/" + time.Now().Format("150405.000000")
	t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM crm_api_audit WHERE path = $1`, marker) })

	r := New(pool)
	before := time.Now().Add(-time.Second)
	for i := 0; i < 250; i++ {
		if err := r.LogAPIRequest(ctx, "GET", marker, 200, "probe", i, "10.0.0.1"); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.CloseAudit(ctx); err != nil {
		t.Fatal(err)
	}

	var n int
	var oldest time.Time
	if err := pool.QueryRow(ctx,
		`SELECT count(*), min(logged_at) FROM crm_api_audit WHERE path = $1`, marker,
	).Scan(&n, &oldest); err != nil {
		t.Fatal(err)
	}
	if n != 250 {
		t.Fatalf("rows after CloseAudit = %d, want 250", n)
	}
	if oldest.Before(before) {
		t.Fatalf("logged_at %v predates the requests (%v)", oldest, before)
	}
}

func TestAPIAuditWithoutPoolIsInert(t *testing.T) {
	var nilRepo *Repository
	if err := nilRepo.LogAPIRequest(context.Background(), "GET", "/", 200, "", 0, ""); err != nil {
		t.Fatal(err)
	}
	if err := nilRepo.CloseAudit(context.Background()); err != nil {
		t.Fatal(err)
	}
	r := &Repository{}
	if err := r.LogAPIRequest(context.Background(), "GET", "/", 200, "", 0, ""); err != nil {
		t.Fatal(err)
	}
	if err := New(nil).CloseAudit(context.Background()); err != nil {
		t.Fatal(err)
	}
}
