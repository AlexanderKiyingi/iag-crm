// Package bridge syncs DMS outlets into CRM bridge tables.
package bridge

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/iag/crm/backend/internal/dmsclient"
	"github.com/iag/crm/backend/internal/events"
	"github.com/iag/crm/backend/internal/store"
)

// Publisher sends CRM events on iag.commercial. *events.Bus satisfies it.
type Publisher interface {
	Enabled() bool
	PublishCommercial(ctx context.Context, eventType string, data map[string]any, key string)
}

// Service coordinates DMS → CRM outlet sync.
type Service struct {
	Repo   *store.Repository
	DMS    *dmsclient.Client
	Events Publisher // optional: without it DMS never learns the link
}

// Result summarizes a sync run.
type Result struct {
	SyncedAt        time.Time `json:"synced_at"`
	OutletsFetched  int       `json:"outlets_fetched"`
	OutletsUpserted int       `json:"outlets_upserted"`
	PendingCreated  int       `json:"pending_created"`
	// LinksSent counts crm.outlet.synced events: new outlets on a normal
	// sync, every outlet on a relink.
	LinksSent int    `json:"links_sent"`
	Events    int    `json:"events"`
	Status    string `json:"status"`
}

// Sync pulls outlets from DMS and updates CRM bridge state. Only outlets it
// copies for the first time are announced to DMS (crm.outlet.synced).
func (s *Service) Sync(ctx context.Context) (Result, error) {
	return s.run(ctx, false)
}

// Relink is Sync that also re-announces every outlet the CRM already has, for
// links DMS never recorded: outlets copied before crm.outlet.synced existed.
// DMS writes nothing for an outlet whose crm_ref already matches.
func (s *Service) Relink(ctx context.Context) (Result, error) {
	return s.run(ctx, true)
}

func (s *Service) run(ctx context.Context, relink bool) (Result, error) {
	res := Result{SyncedAt: time.Now().UTC(), Status: "connected"}
	if s == nil || s.Repo == nil {
		return res, fmt.Errorf("bridge service not configured")
	}
	if s.DMS == nil || !s.DMS.Enabled() {
		res.Status = "dms_unconfigured"
		_ = s.Repo.AppendBridgeSyncLog(ctx, "DMS client not configured — sync skipped")
		return res, nil
	}

	offset := 0
	limit := 100
	for {
		outlets, total, err := s.DMS.ListOutlets(ctx, limit, offset)
		if err != nil {
			_ = s.Repo.AppendBridgeSyncLog(ctx, "DMS sync failed: "+err.Error())
			return res, err
		}
		res.OutletsFetched += len(outlets)
		for _, o := range outlets {
			synced, err := s.Repo.UpsertOutletFromDMS(ctx, o)
			if err != nil {
				slog.Warn("outlet upsert", "id", o.ID, "err", err)
				continue
			}
			if synced.Inserted {
				res.OutletsUpserted++
			}
			if synced.PendingCreated {
				res.PendingCreated++
			}
			if synced.Inserted || relink {
				if PublishOutletSynced(ctx, s.Events, o.ID, o.Name, synced) {
					res.LinksSent++
				}
			}
		}
		offset += len(outlets)
		if offset >= total || len(outlets) == 0 {
			break
		}
	}
	res.Events = res.OutletsUpserted + res.PendingCreated
	_ = s.Repo.TouchBridgeStreams(ctx)
	_ = s.Repo.AppendBridgeSyncLog(ctx, fmt.Sprintf(
		"DMS sync complete: fetched=%d upserted=%d pending=%d links_sent=%d",
		res.OutletsFetched, res.OutletsUpserted, res.PendingCreated, res.LinksSent,
	))
	return res, nil
}

// PublishOutletSynced tells DMS which CRM outlet record stands for its outlet
// and reports whether it sent anything. The bus writes through the CRM outbox,
// which retries until delivery, so one announcement per new outlet is enough.
func PublishOutletSynced(ctx context.Context, pub Publisher, dmsOutletID, name string, synced store.SyncedOutlet) bool {
	if pub == nil || !pub.Enabled() || dmsOutletID == "" || synced.ID == "" {
		return false
	}
	data := map[string]any{
		"dms_ref":       dmsOutletID,
		"crm_ref":       synced.ID,
		"crm_outlet_id": synced.ID,
		"name":          name,
	}
	if synced.AccountID != "" {
		data["crm_account_id"] = synced.AccountID
	}
	pub.PublishCommercial(ctx, events.TypeOutletSynced, data, dmsOutletID)
	return true
}
