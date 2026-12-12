package store

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Seeds won deals across the two retention windows for one owner (so the
// figures are exact regardless of what else the shared test database holds)
// and asserts net revenue retention, logo retention and win rate.
func TestInsightsRetention(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	repo := New(pool)

	owner := "ret-" + uuid.NewString()[:8] + "@iag.com"
	other := "ret-other-" + uuid.NewString()[:8] + "@iag.com"
	now := time.Date(2026, 6, 30, 12, 0, 0, 0, time.UTC)
	prior := now.AddDate(0, -18, 0)  // inside (now-24m, now-12m]
	current := now.AddDate(0, -3, 0) // inside (now-12m, now]
	ancient := now.AddDate(-3, 0, 0) // before both windows

	acct := map[string]string{}
	for _, k := range []string{"retained", "expanded", "churned", "new", "ugx"} {
		acct[k] = repo.NewID()
		if _, err := pool.Exec(ctx, `
			INSERT INTO crm_accounts (id, name, account_type, country, segment, owner, value_display, status)
			VALUES ($1,$2,'customer','UG','coffee',$3,'','active')`, acct[k], "Retention "+k+" "+owner, owner); err != nil {
			t.Fatalf("seed account %s: %v", k, err)
		}
	}
	deal := func(account, dealOwner, stage, currency string, amount float64, wonAt *time.Time) {
		t.Helper()
		if _, err := pool.Exec(ctx, `
			INSERT INTO crm_deals (id, name, account_id, stage, owner, currency, amount, won_at)
			VALUES ($1,'retention deal',$2,$3,$4,$5,$6,$7)`,
			repo.NewID(), account, stage, dealOwner, currency, amount, wonAt); err != nil {
			t.Fatalf("seed deal: %v", err)
		}
	}
	at := func(tm time.Time) *time.Time { return &tm }

	deal(acct["retained"], owner, "won", "USD", 100, at(prior))
	deal(acct["retained"], owner, "won", "USD", 100, at(current))
	deal(acct["expanded"], owner, "won", "USD", 100, at(prior))
	deal(acct["expanded"], owner, "won", "USD", 250, at(current))
	deal(acct["churned"], owner, "won", "USD", 200, at(prior))
	deal(acct["churned"], owner, "won", "USD", 999, at(ancient)) // outside both windows
	deal(acct["new"], owner, "won", "USD", 500, at(current))     // not in the prior cohort
	deal(acct["ugx"], owner, "won", "UGX", 1000, at(prior))
	deal(acct["ugx"], owner, "won", "UGX", 500, at(current))
	deal(acct["churned"], owner, "lost", "USD", 300, nil)
	// Another rep's deal on a cohort account: excluded by scope.
	deal(acct["churned"], other, "won", "USD", 1000, at(current))

	s, err := repo.InsightsSummaryAt(ctx, owner, now)
	if err != nil {
		t.Fatal(err)
	}
	pct := func(key string) float64 {
		t.Helper()
		v, ok := s[key].(*float64)
		if !ok || v == nil {
			t.Fatalf("%s = %#v, want a number", key, s[key])
		}
		return *v
	}
	// USD cohort: retained 100→100, expanded 100→250, churned 200→0 → 350/400.
	if got := pct("net_revenue_retention"); got != 87.5 {
		t.Errorf("net_revenue_retention = %v, want 87.5", got)
	}
	if got := pct("nrr"); got != 87.5 {
		t.Errorf("nrr alias = %v, want 87.5", got)
	}
	if s["nrr_accounts"] != 3 || s["nrr_prior_revenue"] != 400.0 || s["nrr_current_revenue"] != 350.0 {
		t.Errorf("nrr basis = %v accounts, %v prior, %v current", s["nrr_accounts"], s["nrr_prior_revenue"], s["nrr_current_revenue"])
	}
	// Logo: retained, expanded, ugx kept; churned lost → 3/4. "new" is new.
	if got := pct("cohort_retention"); got != 75 {
		t.Errorf("cohort_retention = %v, want 75", got)
	}
	if s["prior_window_accounts"] != 4 || s["retained_accounts"] != 3 || s["new_accounts"] != 1 {
		t.Errorf("logo basis = %v prior, %v retained, %v new", s["prior_window_accounts"], s["retained_accounts"], s["new_accounts"])
	}
	// 9 won, 1 lost.
	if got := pct("win_rate"); got != 90 {
		t.Errorf("win_rate = %v, want 90", got)
	}
	found := false
	for _, cur := range s["net_revenue_retention_by_currency"].([]CurrencyRetention) {
		if cur.Currency == "UGX" {
			found = true
			if cur.NRR == nil || *cur.NRR != 50 {
				t.Errorf("UGX nrr = %v, want 50", cur.NRR)
			}
		}
	}
	if !found {
		t.Errorf("no UGX row in %#v", s["net_revenue_retention_by_currency"])
	}
	w := s["retention_window"].(map[string]any)
	if !w["current_to"].(time.Time).Equal(now) || !w["prior_from"].(time.Time).Equal(now.AddDate(-2, 0, 0)) {
		t.Errorf("window = %v", w)
	}

	// A rep with no deals: every ratio is null, not 0.
	empty, err := repo.InsightsSummaryAt(ctx, "nobody-"+uuid.NewString()[:8]+"@iag.com", now)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"net_revenue_retention", "nrr", "cohort_retention", "win_rate"} {
		if v, ok := empty[k].(*float64); !ok || v != nil {
			t.Errorf("%s = %#v, want nil", k, empty[k])
		}
	}
}

// The audit job lifecycle against the real table: the id is a uuid column
// (the stub's "SEO-xxxxxxxx" ids could never be inserted), a failure carries
// its reason and no score, and an orphaned running job reads as failed.
func TestSEOAuditJobLifecycle(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	repo := New(pool)

	done := uuid.NewString()
	if err := repo.CreateSEOAuditJob(ctx, done, "https://example.com/", "coffee"); err != nil {
		t.Fatal(err)
	}
	findings := []map[string]any{{"id": "title", "severity": "info"}}
	if err := repo.CompleteSEOAuditJob(ctx, done, 91, findings, map[string]any{"final_url": "https://example.com/"}); err != nil {
		t.Fatal(err)
	}
	j, err := repo.GetSEOAuditJob(ctx, done)
	if err != nil {
		t.Fatal(err)
	}
	if j["status"] != "completed" || j["score"] != 91 || j["keyword"] != "coffee" || j["report"] == nil || j["findings"] == nil {
		t.Errorf("completed job = %#v", j)
	}

	failed := uuid.NewString()
	_ = repo.CreateSEOAuditJob(ctx, failed, "https://nope.invalid/", "")
	if err := repo.FailSEOAuditJob(ctx, failed, `could not resolve host "nope.invalid"`); err != nil {
		t.Fatal(err)
	}
	j, _ = repo.GetSEOAuditJob(ctx, failed)
	if _, hasScore := j["score"]; j["status"] != "failed" || hasScore || j["error"] != `could not resolve host "nope.invalid"` {
		t.Errorf("failed job = %#v", j)
	}

	stale := uuid.NewString()
	_ = repo.CreateSEOAuditJob(ctx, stale, "https://example.com/", "")
	if _, err := pool.Exec(ctx, `UPDATE crm_seo_audit_jobs SET created_at = NOW() - interval '10 minutes' WHERE id = $1`, stale); err != nil {
		t.Fatal(err)
	}
	j, _ = repo.GetSEOAuditJob(ctx, stale)
	if j["status"] != "failed" || j["error"] == nil {
		t.Errorf("stale job = %#v", j)
	}
	if _, err := repo.GetSEOAuditJob(ctx, "SEO-1a2b3c4d"); err == nil {
		t.Error("unknown id must error")
	}
}
