package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/iag/crm/backend/internal/dmsclient"
)

// A DMS outlet gets one CRM row however it arrives: the bridge sync and
// dms.outlet.created both land on the same crm_outlets row and the same
// pending import, and each call returns that row's id so it can go back to
// DMS as crm_ref.
func TestIntegration_DMSOutletLandsOnOneCRMRow(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	repo := New(pool)
	dmsID := fmt.Sprintf("OUT-LINK-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM crm_bridge_pending_imports WHERE dms_outlet_id = $1`, dmsID)
		_, _ = pool.Exec(ctx, `DELETE FROM crm_outlets WHERE dms_ref = $1`, dmsID)
	})

	// The event arrives first: id and name only.
	first, err := repo.EnsureOutletFromDMS(ctx, dmsID, "Kampala Corner Shop")
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if first.ID == "" || !first.Inserted || !first.PendingCreated {
		t.Fatalf("first ensure = %+v, want a new row with a pending import", first)
	}

	// A redelivered event changes nothing and opens no second import.
	again, err := repo.EnsureOutletFromDMS(ctx, dmsID, "Kampala Corner Shop")
	if err != nil {
		t.Fatalf("ensure again: %v", err)
	}
	if again.ID != first.ID || again.Inserted || again.PendingCreated {
		t.Fatalf("second ensure = %+v, want the same row %s untouched", again, first.ID)
	}

	// The full sync then fills in what the event could not carry.
	synced, err := repo.UpsertOutletFromDMS(ctx, dmsclient.Outlet{
		ID: dmsID, Name: "Kampala Corner Shop Ltd", Address: "Kampala", Channel: "Retail", Score: "A",
	})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if synced.ID != first.ID || synced.Inserted || synced.PendingCreated {
		t.Fatalf("upsert = %+v, want an update of row %s", synced, first.ID)
	}
	var name, city string
	var health, imports int
	if err := pool.QueryRow(ctx, `SELECT name, city, health FROM crm_outlets WHERE dms_ref = $1`, dmsID).
		Scan(&name, &city, &health); err != nil {
		t.Fatalf("read outlet: %v", err)
	}
	if name != "Kampala Corner Shop Ltd" || city != "Kampala" || health != 90 {
		t.Fatalf("outlet = %q/%q/%d, want the synced values", name, city, health)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM crm_bridge_pending_imports WHERE dms_outlet_id = $1`, dmsID).
		Scan(&imports); err != nil {
		t.Fatalf("count imports: %v", err)
	}
	if imports != 1 {
		t.Fatalf("pending imports = %d, want 1", imports)
	}

	// A late event after the sync keeps the synced values.
	if _, err := repo.EnsureOutletFromDMS(ctx, dmsID, "stale name"); err != nil {
		t.Fatalf("late ensure: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT name FROM crm_outlets WHERE dms_ref = $1`, dmsID).Scan(&name); err != nil {
		t.Fatalf("reread: %v", err)
	}
	if name != "Kampala Corner Shop Ltd" {
		t.Fatalf("late event overwrote name with %q", name)
	}
}

// A sync that sees a new outlet inserts it and reports the new CRM id.
func TestIntegration_SyncInsertsNewDMSOutlet(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	repo := New(pool)
	dmsID := fmt.Sprintf("OUT-NEW-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM crm_bridge_pending_imports WHERE dms_outlet_id = $1`, dmsID)
		_, _ = pool.Exec(ctx, `DELETE FROM crm_outlets WHERE dms_ref = $1`, dmsID)
	})
	got, err := repo.UpsertOutletFromDMS(ctx, dmsclient.Outlet{ID: dmsID, Name: "Gulu Depot", Channel: "Wholesale"})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if got.ID == "" || !got.Inserted || !got.PendingCreated || got.AccountID != "" {
		t.Fatalf("upsert = %+v, want a new unlinked row with a pending import", got)
	}
}
