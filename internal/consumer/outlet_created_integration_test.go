package consumer

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	platformevents "github.com/alvor-technologies/iag-platform-go/events"
	"github.com/jackc/pgx/v5/pgxpool"

	crmDB "github.com/iag/crm/backend/db"
	"github.com/iag/crm/backend/internal/migrate"
	"github.com/iag/crm/backend/internal/store"
)

type recordingPublisher struct{ sent []map[string]any }

func (p *recordingPublisher) Enabled() bool { return true }
func (p *recordingPublisher) PublishCommercial(_ context.Context, _ string, data map[string]any, _ string) {
	p.sent = append(p.sent, data)
}

// The operations consumer keeps no dedupe table, so a redelivered
// dms.outlet.created must be harmless: one CRM outlet, one pending import,
// one link sent back to DMS.
func TestIntegration_OutletCreatedTwiceLinksOnce(t *testing.T) {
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
	dmsID := fmt.Sprintf("OUT-EVT-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM crm_bridge_pending_imports WHERE dms_outlet_id = $1`, dmsID)
		_, _ = pool.Exec(ctx, `DELETE FROM crm_outlets WHERE dms_ref = $1`, dmsID)
	})
	pub := &recordingPublisher{}
	h := OnlyTypes(&Handler{Repo: store.New(pool), Events: pub}, TypeOutletCreated)
	env := platformevents.Envelope{ID: "e1", Type: TypeOutletCreated, Source: "iag.dms",
		Data: map[string]any{"id": dmsID, "name": "Lira Kiosk"}}
	for i := 0; i < 2; i++ {
		if err := h.Handle(ctx, env); err != nil {
			t.Fatalf("handle %d: %v", i, err)
		}
	}
	var outlets, imports int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM crm_outlets WHERE dms_ref = $1`, dmsID).Scan(&outlets)
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM crm_bridge_pending_imports WHERE dms_outlet_id = $1`, dmsID).Scan(&imports)
	if outlets != 1 || imports != 1 || len(pub.sent) != 1 {
		t.Fatalf("outlets=%d imports=%d links=%d, want 1/1/1", outlets, imports, len(pub.sent))
	}
	if pub.sent[0]["dms_ref"] != dmsID || pub.sent[0]["crm_ref"] == "" {
		t.Fatalf("link payload = %v", pub.sent[0])
	}
}
