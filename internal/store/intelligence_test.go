package store

import (
	"strings"
	"testing"
	"time"
)

var diagNow = time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

func daysAgo(n int) *time.Time {
	t := diagNow.Add(-time.Duration(n) * 24 * time.Hour)
	return &t
}

func daysAhead(n int) *time.Time {
	t := diagNow.Add(time.Duration(n) * 24 * time.Hour)
	return &t
}

// healthy is a deal no rule should fire on; each test breaks one thing.
func healthy() DealFacts {
	return DealFacts{
		ID: "d1", Name: "Healthy", Account: "Acme", AccountID: "a1", Owner: "rep@x",
		Stage: "proposal", Probability: 58, Amount: 1000, Currency: "USD",
		CloseDate: daysAhead(30), CreatedAt: *daysAgo(40), UpdatedAt: *daysAgo(2),
		LastActivityAt: daysAgo(3), PlannedCount: 1, NextDueAt: daysAhead(2),
		AccountContacts: 2, HasPrimaryContact: true,
	}
}

func rules(fs []Finding) map[string]string {
	out := map[string]string{}
	for _, f := range fs {
		out[f.Rule] = f.Severity
		if f.Reason == "" || f.Title == "" || f.Action == "" {
			panic("finding without explanation: " + f.Rule)
		}
	}
	return out
}

func TestDiagnoseHealthyDealHasNoFindings(t *testing.T) {
	if fs := Diagnose(healthy(), diagNow); len(fs) != 0 {
		t.Fatalf("healthy deal produced %v", rules(fs))
	}
}

func TestDiagnoseClosedDealsAreSkipped(t *testing.T) {
	f := healthy()
	f.Stage, f.CloseDate, f.PlannedCount = "won", daysAgo(90), 0
	if fs := Diagnose(f, diagNow); len(fs) != 0 {
		t.Fatalf("won deal produced %v", rules(fs))
	}
}

func TestDiagnoseRules(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*DealFacts)
		rule   string
		sev    string
		reason string
	}{
		{"close date passed", func(f *DealFacts) { f.CloseDate = daysAgo(5) }, RuleCloseDatePassed, SeverityHigh, "passed 5 days ago"},
		{"close soon early stage (≤7d)", func(f *DealFacts) { f.Stage, f.Probability, f.CloseDate = "lead", 18, daysAhead(5) }, RuleCloseSoonEarlyStage, SeverityHigh, "in 5 days"},
		{"close soon early stage (≤14d)", func(f *DealFacts) { f.Stage, f.Probability, f.CloseDate = "qualified", 38, daysAhead(10) }, RuleCloseSoonEarlyStage, SeverityMedium, "still in qualified"},
		{"no close date", func(f *DealFacts) { f.CloseDate = nil }, RuleNoCloseDate, SeverityLow, "no expected close date"},
		{"stale 14d", func(f *DealFacts) { f.LastActivityAt = daysAgo(20) }, RuleNoRecentActivity, SeverityMedium, "20 days"},
		{"stale 30d", func(f *DealFacts) { f.LastActivityAt = daysAgo(45) }, RuleNoRecentActivity, SeverityHigh, "45 days"},
		{"never any activity", func(f *DealFacts) { f.LastActivityAt = nil }, RuleNoRecentActivity, SeverityHigh, "since the deal was created 40 days ago"},
		{"no next step, late stage", func(f *DealFacts) { f.PlannedCount, f.NextDueAt = 0, nil }, RuleNoNextStep, SeverityMedium, "Nothing is planned"},
		{"overdue follow-up", func(f *DealFacts) { f.OverdueCount = 2 }, RuleOverdueFollowUp, SeverityMedium, "2 activities planned on this deal are past due"},
		{"probability too high", func(f *DealFacts) { f.Stage, f.Probability = "negotiation", 5 }, RuleProbabilityMismatch, SeverityLow, "low for a negotiation-stage"},
		{"no account", func(f *DealFacts) { f.AccountID = "" }, RuleMissingPrimaryContact, SeverityLow, "not linked to an account"},
		{"no contacts, late stage", func(f *DealFacts) { f.AccountContacts, f.HasPrimaryContact = 0, false }, RuleMissingPrimaryContact, SeverityMedium, "has no contacts"},
		{"no primary", func(f *DealFacts) { f.HasPrimaryContact = false }, RuleMissingPrimaryContact, SeverityLow, "marked primary"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := healthy()
			c.mutate(&f)
			fs := Diagnose(f, diagNow)
			var hit *Finding
			for i := range fs {
				if fs[i].Rule == c.rule {
					hit = &fs[i]
				}
			}
			if hit == nil {
				t.Fatalf("rule %s did not fire; got %v", c.rule, rules(fs))
			}
			if hit.Severity != c.sev {
				t.Errorf("severity %s, want %s", hit.Severity, c.sev)
			}
			if !strings.Contains(hit.Reason, c.reason) {
				t.Errorf("reason %q lacks %q", hit.Reason, c.reason)
			}
			if m := hit.Map(); m["priority"] != c.sev || m["deal_id"] != "d1" || m["type"] != c.rule {
				t.Errorf("map shape: %v", m)
			}
		})
	}
}

func TestSortFindingsBySeverityThenAmount(t *testing.T) {
	small, big := healthy(), healthy()
	small.ID, small.Amount = "small", 10
	big.ID, big.Amount = "big", 1e6
	fs := []Finding{
		{Rule: "a", Severity: SeverityLow, Deal: big},
		{Rule: "b", Severity: SeverityHigh, Deal: small},
		{Rule: "c", Severity: SeverityHigh, Deal: big},
		{Rule: "d", Severity: SeverityMedium, Deal: small},
	}
	SortFindings(fs)
	got := []string{}
	for _, f := range fs {
		got = append(got, f.Rule)
	}
	if strings.Join(got, "") != "cbda" {
		t.Fatalf("order %v, want c b d a", got)
	}
}

func TestDealSignals(t *testing.T) {
	f := healthy()
	if s := DealSignals(f, diagNow); len(s) != 0 {
		t.Fatalf("healthy deal signals: %v", s)
	}
	f.CloseDate = daysAgo(3)
	f.UpdatedAt, f.LastActivityAt = *daysAgo(70), daysAgo(65)
	got := map[string]Signal{}
	for _, s := range DealSignals(f, diagNow) {
		got[s.Type] = s
	}
	if s := got[SignalCloseDatePassed]; s.Strength != SeverityHigh || s.Kind != SignalKindRisk || s.DealID != "d1" || s.AccountID != "a1" {
		t.Errorf("close date slip: %+v", s)
	}
	if s := got[SignalDealStalled]; s.Strength != SeverityHigh || !strings.Contains(s.Reason, "65 days") {
		t.Errorf("stalled: %+v", s)
	}
	// A recent activity un-stalls it even when the record itself is old.
	f.LastActivityAt = daysAgo(1)
	for _, s := range DealSignals(f, diagNow) {
		if s.Type == SignalDealStalled {
			t.Error("deal with activity yesterday reported stalled")
		}
	}
	f.Stage = "lost"
	if s := DealSignals(f, diagNow); len(s) != 0 {
		t.Error("closed deal produced signals")
	}
}

func TestAccountSignals(t *testing.T) {
	quiet := AccountFacts{ID: "a1", Name: "Acme", CreatedAt: *daysAgo(400), OpenDeals: 2, LastActivityAt: daysAgo(40)}
	s := AccountSignals(quiet, diagNow)
	if len(s) != 1 || s[0].Type != SignalAccountQuiet || s[0].Strength != SeverityMedium || s[0].ID != "account_gone_quiet:a1" {
		t.Fatalf("quiet account: %+v", s)
	}
	// No open deals: silence is not a risk.
	quiet.OpenDeals = 0
	if s := AccountSignals(quiet, diagNow); len(s) != 0 {
		t.Fatalf("quiet account without deals: %+v", s)
	}
	busy := AccountFacts{ID: "a2", Name: "Busy", CreatedAt: *daysAgo(10), OpenDeals: 1, LastActivityAt: daysAgo(1), RecentCount: 4}
	s = AccountSignals(busy, diagNow)
	if len(s) != 1 || s[0].Type != SignalEngagementUp || s[0].Kind != SignalKindBuying || s[0].Strength != SeverityMedium {
		t.Fatalf("engaged account: %+v", s)
	}
	m := s[0].Map()
	for _, k := range []string{"id", "account_id", "account", "signal", "strength", "action", "observed_at", "type", "kind", "reason"} {
		if _, ok := m[k]; !ok {
			t.Errorf("signal map lacks %q", k)
		}
	}
}

func TestCSVSafe(t *testing.T) {
	for in, want := range map[string]string{
		"=HYPERLINK(1)": "'=HYPERLINK(1)", "+1": "'+1", "@x": "'@x", "-12.5": "-12.5", "-cmd": "'-cmd",
		"plain": "plain", "": "",
	} {
		if got := csvSafe(in); got != want {
			t.Errorf("csvSafe(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestExportPages(t *testing.T) {
	if e := ExportPageEntities("Dashboard"); len(e) != 4 {
		t.Errorf("dashboard entities %v", e)
	}
	if e := ExportPageEntities("forecasts"); len(e) != 1 || e[0] != "deals" {
		t.Errorf("forecasts entities %v", e)
	}
	if ExportPageEntities("nope") != nil {
		t.Error("unknown page accepted")
	}
	for _, e := range ExportPages() {
		for _, name := range ExportPageEntities(e) {
			if _, ok := exportEntities[name]; !ok {
				t.Errorf("page %s names unknown entity %s", e, name)
			}
		}
	}
	if ValidExportRange("decade") || !ValidExportRange("quarter") {
		t.Error("range validation")
	}
}

// Exports carry no database ids: no id-shaped column anywhere, links are
// written as names or numbers, and numbered records lead with their number.
func TestExportColumnsCarryNoIDs(t *testing.T) {
	for name, e := range exportEntities {
		for _, c := range e.columns {
			if c.header == "id" || strings.HasSuffix(c.header, "_id") {
				t.Errorf("%s export has id column %q", name, c.header)
			}
			if c.expr == "id" || strings.HasSuffix(c.expr, "_id") {
				t.Errorf("%s export column %q reads an id (%s)", name, c.header, c.expr)
			}
		}
	}
	for _, name := range []string{"deals", "leads", "tickets", "quotes"} {
		if got := exportEntities[name].columns[0].header; got != "ref" {
			t.Errorf("%s export starts with %q, want ref", name, got)
		}
	}
	has := func(entity, header string) bool {
		for _, c := range exportEntities[entity].columns {
			if c.header == header {
				return true
			}
		}
		return false
	}
	for _, want := range [][2]string{{"activities", "deal"}, {"activities", "contact"}, {"quotes", "deal"}} {
		if !has(want[0], want[1]) {
			t.Errorf("%s export lacks a %q column", want[0], want[1])
		}
	}
}

func TestBlankUUID(t *testing.T) {
	for in, want := range map[string]string{
		"3f2b8c1e-4d5a-4b6c-8d7e-9f0a1b2c3d4e": "",
		"3F2B8C1E-4D5A-4B6C-8D7E-9F0A1B2C3D4E": "",
		"QT-0001":                              "QT-0001",
		"Acme 3f2b8c1e":                        "Acme 3f2b8c1e",
		"":                                     "",
	} {
		if got := blankUUID(in); got != want {
			t.Errorf("blankUUID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFormatRef(t *testing.T) {
	for _, c := range []struct {
		prefix string
		n      int
		want   string
	}{{"DL", 1, "DL-0001"}, {"LD", 42, "LD-0042"}, {"TK", 9999, "TK-9999"}, {"TK", 10000, "TK-10000"}} {
		if got := formatRef(c.prefix, c.n); got != c.want {
			t.Errorf("formatRef(%q, %d) = %q, want %q", c.prefix, c.n, got, c.want)
		}
	}
}
