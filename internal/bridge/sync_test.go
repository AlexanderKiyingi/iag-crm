package bridge

import (
	"context"
	"testing"

	"github.com/iag/crm/backend/internal/events"
	"github.com/iag/crm/backend/internal/store"
)

type recordingPublisher struct {
	enabled bool
	sent    []map[string]any
	types   []string
	keys    []string
}

func (p *recordingPublisher) Enabled() bool { return p.enabled }
func (p *recordingPublisher) PublishCommercial(_ context.Context, eventType string, data map[string]any, key string) {
	p.types = append(p.types, eventType)
	p.sent = append(p.sent, data)
	p.keys = append(p.keys, key)
}

// DMS reads crm_ref (and, for older consumers, crm_account_id) off this event
// to fill dms_outlets.crm_ref, keyed by its own outlet id.
func TestPublishOutletSyncedCarriesBothRefs(t *testing.T) {
	pub := &recordingPublisher{enabled: true}
	PublishOutletSynced(context.Background(), pub, "OUT-7", "Corner Shop",
		store.SyncedOutlet{ID: "crm-1", AccountID: "acct-9"})

	if len(pub.sent) != 1 || pub.types[0] != events.TypeOutletSynced || pub.keys[0] != "OUT-7" {
		t.Fatalf("published %v %v, want one %s keyed OUT-7", pub.types, pub.keys, events.TypeOutletSynced)
	}
	d := pub.sent[0]
	if d["dms_ref"] != "OUT-7" || d["crm_ref"] != "crm-1" || d["crm_account_id"] != "acct-9" || d["name"] != "Corner Shop" {
		t.Fatalf("payload = %v", d)
	}
}

// Without a linked account the event must not carry crm_account_id: DMS reads
// that key before crm_ref in older builds, and an empty value is no link.
func TestPublishOutletSyncedWithoutAccount(t *testing.T) {
	pub := &recordingPublisher{enabled: true}
	PublishOutletSynced(context.Background(), pub, "OUT-7", "Corner Shop", store.SyncedOutlet{ID: "crm-1"})
	if _, ok := pub.sent[0]["crm_account_id"]; ok {
		t.Fatalf("payload carries crm_account_id: %v", pub.sent[0])
	}
}

func TestPublishOutletSyncedSkipsWhenItCannot(t *testing.T) {
	ctx := context.Background()
	PublishOutletSynced(ctx, nil, "OUT-7", "x", store.SyncedOutlet{ID: "crm-1"}) // no bus: no panic

	off := &recordingPublisher{enabled: false}
	PublishOutletSynced(ctx, off, "OUT-7", "x", store.SyncedOutlet{ID: "crm-1"})
	on := &recordingPublisher{enabled: true}
	PublishOutletSynced(ctx, on, "", "x", store.SyncedOutlet{ID: "crm-1"})
	PublishOutletSynced(ctx, on, "OUT-7", "x", store.SyncedOutlet{})
	if len(off.sent)+len(on.sent) != 0 {
		t.Fatalf("published %d events, want none", len(off.sent)+len(on.sent))
	}
}

func TestPublishOutletSyncedReportsWhetherItSent(t *testing.T) {
	ctx := context.Background()
	if PublishOutletSynced(ctx, nil, "OUT-7", "x", store.SyncedOutlet{ID: "crm-1"}) {
		t.Fatal("reported a send with no bus")
	}
	if !PublishOutletSynced(ctx, &recordingPublisher{enabled: true}, "OUT-7", "x", store.SyncedOutlet{ID: "crm-1"}) {
		t.Fatal("reported no send")
	}
}
