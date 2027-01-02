package store

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var intelCleanup = []string{
	`DELETE FROM crm_export_jobs WHERE requested_by LIKE '%intel.test'`,
	`DELETE FROM crm_activities WHERE owner LIKE '%@intel.test'`,
	`DELETE FROM crm_tickets WHERE owner LIKE '%@intel.test'`,
	`DELETE FROM crm_quotes WHERE owner LIKE '%@intel.test'`,
	`DELETE FROM crm_deals WHERE owner LIKE '%@intel.test'`,
	`DELETE FROM crm_contacts WHERE owner LIKE '%@intel.test'`,
	`DELETE FROM crm_accounts WHERE owner LIKE '%@intel.test'`,
}

var uuidInText = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

const (
	intelRep   = "rep@intel.test"
	intelOther = "other@intel.test"
)

type intelSeed struct {
	repAccount, otherAccount, repDeal, otherDeal string
}

// seedIntel writes two reps' worth of records: each owns an account, a deal
// whose close date has passed, and a P1 ticket; the other rep logged an
// activity on the rep's account (activity scope includes it for the rep).
func seedIntel(t *testing.T, pool *pgxpool.Pool) intelSeed {
	t.Helper()
	ctx := context.Background()
	clean := func() {
		for _, q := range intelCleanup {
			if _, err := pool.Exec(ctx, q); err != nil {
				t.Fatalf("clean: %v", err)
			}
		}
	}
	clean()
	// Other suites DELETE FROM crm_accounts; tickets and contacts restrict
	// that, so nothing seeded here may outlive the test.
	t.Cleanup(clean)
	repo := New(pool)
	s := intelSeed{repAccount: repo.NewID(), otherAccount: repo.NewID(), repDeal: repo.NewID(), otherDeal: repo.NewID()}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("seed %q: %v", q, err)
		}
	}
	for _, a := range []struct{ id, name, owner string }{
		{s.repAccount, "Rep Intel Co", intelRep}, {s.otherAccount, "Other Intel Co", intelOther},
	} {
		exec(`INSERT INTO crm_accounts (id, name, account_type, country, segment, owner, value_display, status, created_at)
		      VALUES ($1,$2,'customer','UG','coffee',$3,'','active', NOW() - interval '200 days')`, a.id, a.name, a.owner)
	}
	exec(`INSERT INTO crm_contacts (id, account_id, account_name, name, owner, is_primary)
	      VALUES ($1,$2,'Rep Intel Co','Buyer One',$3,false)`, repo.NewID(), s.repAccount, intelRep)
	for _, d := range []struct{ id, name, account, owner string }{
		{s.repDeal, "=Rep Intel Deal", s.repAccount, intelRep}, {s.otherDeal, "Other Intel Deal", s.otherAccount, intelOther},
	} {
		exec(`INSERT INTO crm_deals (id, name, account_id, account_name, stage, probability, owner, currency, amount,
		                             close_date, created_at, updated_at)
		      VALUES ($1,$2,$3,'x','proposal',58,$4,'USD',5000, CURRENT_DATE - 10, NOW() - interval '90 days', NOW() - interval '70 days')`,
			d.id, d.name, d.account, d.owner)
	}
	exec(`INSERT INTO crm_activities (id, activity_type, subject, account_id, owner, status, occurred_at)
	      VALUES ($1,'call','Manager call on rep account',$2,$3,'done', NOW() - interval '40 days')`, repo.NewID(), s.repAccount, intelOther)
	for _, tk := range []struct{ account, owner string }{{s.repAccount, intelRep}, {s.otherAccount, intelOther}} {
		exec(`INSERT INTO crm_tickets (id, account_id, account_name, subject, priority, status, owner)
		      VALUES ($1,$2,'x','Broken grinder','P1','open',$3)`, repo.NewID(), tk.account, tk.owner)
	}
	return s
}

func TestIntegration_DiagnosticsAreCallerScoped(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	s := seedIntel(t, pool)
	repo := New(pool)
	now := time.Now().UTC()

	fs, checked, err := repo.DealDiagnostics(ctx, intelRep, "", now, 0)
	if err != nil {
		t.Fatal(err)
	}
	if checked != 1 {
		t.Fatalf("rep checked %d deals, want 1", checked)
	}
	got := map[string]bool{}
	for _, f := range fs {
		if f.Deal.ID != s.repDeal {
			t.Fatalf("rep saw a finding on someone else's deal %s", f.Deal.ID)
		}
		got[f.Rule] = true
	}
	for _, r := range []string{RuleCloseDatePassed, RuleNoRecentActivity, RuleNoNextStep, RuleMissingPrimaryContact} {
		if !got[r] {
			t.Errorf("rule %s did not fire on the seeded deal; got %v", r, got)
		}
	}
	// The other rep's deal by id: not visible, so not found.
	if _, _, err := repo.DealDiagnostics(ctx, intelRep, s.otherDeal, now, 0); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("other's deal by id: %v, want ErrNoRows", err)
	}
	if _, _, err := repo.DealDiagnostics(ctx, intelRep, "not-a-uuid", now, 0); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("malformed id: %v, want ErrNoRows", err)
	}
	// Own deal by id, and the unscoped (manager) view sees both.
	if one, _, err := repo.DealDiagnostics(ctx, intelRep, s.repDeal, now, 0); err != nil || len(one) == 0 {
		t.Fatalf("own deal by id: %v %d", err, len(one))
	}
	all, err := repo.DealFactsFor(ctx, "", "")
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, f := range all {
		if f.ID == s.repDeal || f.ID == s.otherDeal {
			seen++
		}
	}
	if seen != 2 {
		t.Fatalf("unscoped saw %d of the 2 seeded deals", seen)
	}
}

func TestIntegration_SignalsAreComputedAndScoped(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	s := seedIntel(t, pool)
	repo := New(pool)

	sigs, err := repo.ComputeSignals(ctx, intelRep, time.Now().UTC(), 100)
	if err != nil {
		t.Fatal(err)
	}
	types := map[string]bool{}
	for _, sg := range sigs {
		if sg.AccountID == s.otherAccount || sg.DealID == s.otherDeal {
			t.Fatalf("rep saw a signal on another rep's record: %+v", sg)
		}
		types[sg.Type] = true
	}
	for _, want := range []string{SignalCloseDatePassed, SignalDealStalled, SignalAccountQuiet, SignalCriticalTicket} {
		if !types[want] {
			t.Errorf("signal %s missing; got %v", want, types)
		}
	}
	// Unscoped sees the other rep's records too.
	all, err := repo.ComputeSignals(ctx, "", time.Now().UTC(), 100)
	if err != nil {
		t.Fatal(err)
	}
	other := false
	for _, sg := range all {
		if sg.DealID == s.otherDeal {
			other = true
		}
	}
	if !other {
		t.Error("unscoped caller did not see the other rep's deal signals")
	}
}

func TestIntegration_ExportGeneratesScopedFiles(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seed := seedIntel(t, pool)
	repo := New(pool)
	// An activity linked to a deal and a contact: the export names both
	// rather than writing their ids.
	var contactID string
	if err := pool.QueryRow(ctx, `SELECT id FROM crm_contacts WHERE owner = $1 AND name = 'Buyer One'`, intelRep).Scan(&contactID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO crm_activities (id, activity_type, subject, account_id, account_name, deal_id, contact_id, owner, status, occurred_at)
	      VALUES ($1,'meeting','Linked export activity',$2,'Rep Intel Co',$3,$4,$5,'done', NOW())`,
		repo.NewID(), seed.repAccount, seed.repDeal, contactID, intelRep); err != nil {
		t.Fatal(err)
	}

	run := func(page, rng string) ExportJob {
		t.Helper()
		id := repo.NewID()
		if err := repo.CreateExportJob(ctx, id, page, rng, "csv", "sub:rep-intel.test"); err != nil {
			t.Fatal(err)
		}
		_ = repo.RunExportJob(ctx, ExportRequest{JobID: id, Page: page, Range: rng, RequestedBy: "sub:rep-intel.test", ScopeOwner: intelRep})
		job, err := repo.GetExportJob(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return job
	}

	// One entity: a CSV holding the rep's deal and not the other rep's.
	job := run("deals", "all")
	if job.Status != "completed" || !job.HasFile || job.RowCounts["deals"] != 1 {
		t.Fatalf("deals export: %+v", job)
	}
	if job.ResultURL != "/v1/exports/jobs/"+job.ID+"/download" {
		t.Errorf("result_url %q", job.ResultURL)
	}
	f, err := repo.ExportFileContent(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	body := string(f.Content)
	if !strings.HasPrefix(f.ContentType, "text/csv") || !strings.HasSuffix(f.Filename, ".csv") {
		t.Errorf("file %s %s", f.Filename, f.ContentType)
	}
	if !strings.Contains(body, "'=Rep Intel Deal") {
		t.Errorf("rep deal missing or formula not defused:\n%s", body)
	}
	if strings.Contains(body, "Other Intel Deal") {
		t.Fatal("export leaked another rep's deal")
	}

	// Several entities: a zip of CSVs. Activities use the activity scope,
	// so the other rep's call on the rep's account is included.
	// "year" is the calendar year, so rows must sit inside it whatever today's
	// date is: a fixed "40 days ago" fell into last year in the first weeks of January.
	if _, err := pool.Exec(ctx, `UPDATE crm_activities SET occurred_at = NOW() WHERE subject = 'Manager call on rep account'`); err != nil {
		t.Fatal(err)
	}
	job = run("dashboard", "year")
	if job.Status != "completed" || !strings.HasSuffix(job.Filename, ".zip") {
		t.Fatalf("dashboard export: %+v", job)
	}
	f, _ = repo.ExportFileContent(ctx, job.ID)
	zr, err := zip.NewReader(bytes.NewReader(f.Content), int64(len(f.Content)))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, zf := range zr.File {
		rc, _ := zf.Open()
		b, _ := io.ReadAll(rc)
		rc.Close()
		files[zf.Name] = string(b)
	}
	for _, n := range []string{"deals.csv", "accounts.csv", "leads.csv", "activities.csv"} {
		if _, ok := files[n]; !ok {
			t.Errorf("zip lacks %s", n)
		}
	}
	if !strings.Contains(files["activities.csv"], "Manager call on rep account") {
		t.Error("activity on the rep's account missing from activities.csv")
	}
	// No export carries a database id: no id columns, and no uuid anywhere.
	headers := map[string]string{
		"deals.csv":      "ref,name,account,stage,",
		"accounts.csv":   "name,type,",
		"leads.csv":      "ref,name,company,",
		"activities.csv": "type,subject,account,deal,contact,owner,",
	}
	for name, want := range headers {
		if !strings.HasPrefix(files[name], want) {
			t.Errorf("%s header = %q, want prefix %q", name, strings.SplitN(files[name], "\n", 2)[0], want)
		}
		if uuidInText.MatchString(files[name]) {
			t.Errorf("%s contains a uuid:\n%s", name, files[name])
		}
	}
	// The linked deal has no number (seeded without one), so its name stands in.
	if !strings.Contains(files["activities.csv"], "Linked export activity,Rep Intel Co,'=Rep Intel Deal,Buyer One,") {
		t.Errorf("linked activity does not name its deal and contact:\n%s", files["activities.csv"])
	}
	// The deals file leads with the deal number.
	if _, err := pool.Exec(ctx, `UPDATE crm_deals SET ref = 'DL-7777' WHERE id = $1`, seed.repDeal); err != nil {
		t.Fatal(err)
	}
	job = run("deals", "all")
	f, _ = repo.ExportFileContent(ctx, job.ID)
	if !strings.Contains(string(f.Content), "\nDL-7777,'=Rep Intel Deal,") {
		t.Errorf("deals.csv does not lead with the ref:\n%s", f.Content)
	}
	job = run("tickets", "all")
	f, _ = repo.ExportFileContent(ctx, job.ID)
	if !strings.HasPrefix(string(f.Content), "ref,subject,account,") || uuidInText.Match(f.Content) {
		t.Errorf("tickets.csv:\n%s", f.Content)
	}
	if strings.Contains(files["accounts.csv"], "Other Intel Co") {
		t.Fatal("export leaked another rep's account")
	}

	// Forecast: open deals closing in the range. The seeded deal closed ten
	// days ago, so this week's forecast is empty (header only), not failed.
	job = run("forecasts", "week")
	if job.Status != "completed" || job.RowCounts["deals"] != 0 {
		t.Fatalf("forecast export: %+v", job)
	}

	// Failure is recorded on the job with a message, not left running.
	job = run("no-such-page", "week")
	if job.Status != "failed" || job.Error == "" || job.HasFile {
		t.Fatalf("failed export: %+v", job)
	}
}
