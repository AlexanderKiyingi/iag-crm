package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	crmDB "github.com/iag/crm/backend/db"
	"github.com/iag/crm/backend/internal/dmsclient"
	"github.com/iag/crm/backend/internal/migrate"
	"github.com/iag/crm/backend/internal/store"
)

// A normal sync announces only outlets it copies for the first time; a repeat
// sync sends nothing; Relink re-announces every outlet.
func TestIntegration_SyncAnnouncesNewOutletsAndRelinkAll(t *testing.T) {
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

	sfx := fmt.Sprint(time.Now().UnixNano())
	outlets := []dmsclient.Outlet{
		{ID: "OUT-SYNC-A-" + sfx, Name: "Shop A", Channel: "Kiosk"},
		{ID: "OUT-SYNC-B-" + sfx, Name: "Shop B", Channel: "Retail"},
	}
	t.Cleanup(func() {
		for _, o := range outlets {
			_, _ = pool.Exec(ctx, `DELETE FROM crm_bridge_pending_imports WHERE dms_outlet_id = $1`, o.ID)
			_, _ = pool.Exec(ctx, `DELETE FROM crm_outlets WHERE dms_ref = $1`, o.ID)
		}
	})
	dms := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/outlets" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": outlets, "meta": map[string]any{"total": len(outlets)}})
	}))
	t.Cleanup(dms.Close)

	pub := &recordingPublisher{enabled: true}
	svc := &Service{Repo: store.New(pool), DMS: dmsclient.New(dmsclient.Config{BaseURL: dms.URL}), Events: pub}

	first, err := svc.Sync(ctx)
	if err != nil {
		t.Fatalf("first sync: %v", err)
	}
	if first.OutletsUpserted != 2 || first.LinksSent != 2 || len(pub.sent) != 2 {
		t.Fatalf("first sync = %+v, %d events; want 2 new outlets announced", first, len(pub.sent))
	}

	again, err := svc.Sync(ctx)
	if err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if again.OutletsUpserted != 0 || again.LinksSent != 0 || len(pub.sent) != 2 {
		t.Fatalf("second sync = %+v, %d events total; want nothing new sent", again, len(pub.sent))
	}

	relinked, err := svc.Relink(ctx)
	if err != nil {
		t.Fatalf("relink: %v", err)
	}
	if relinked.LinksSent != 2 || len(pub.sent) != 4 {
		t.Fatalf("relink = %+v, %d events total; want every outlet re-announced", relinked, len(pub.sent))
	}
	// The relinked refs are the same CRM rows the first sync announced.
	for i := 0; i < 2; i++ {
		if pub.sent[i]["crm_ref"] != pub.sent[i+2]["crm_ref"] || pub.sent[i]["dms_ref"] != pub.sent[i+2]["dms_ref"] {
			t.Fatalf("relink announced %v, first sync %v", pub.sent[i+2], pub.sent[i])
		}
	}
}
