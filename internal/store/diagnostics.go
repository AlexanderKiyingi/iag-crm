package store

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/iag/crm/backend/internal/models"
)

// Deal diagnostics: explainable rules over a deal's own data — its stage,
// close date, probability, the activities logged against it and the contacts
// on its account. Every finding says which rule fired and why, with the
// numbers it used, so a rep can check it against the record.
//
// Replaces AISuggestions' fixed rule (the five largest proposal/negotiation
// deals across every owner, with a rotating "priority").

// Diagnostic rule codes. The code is the finding's "rule" and "type".
const (
	RuleCloseDatePassed       = "close_date_passed"
	RuleCloseSoonEarlyStage   = "close_soon_early_stage"
	RuleNoCloseDate           = "no_close_date"
	RuleNoRecentActivity      = "no_recent_activity"
	RuleNoNextStep            = "no_next_step"
	RuleOverdueFollowUp       = "overdue_follow_up"
	RuleProbabilityMismatch   = "probability_stage_mismatch"
	RuleMissingPrimaryContact = "missing_primary_contact"
)

// DiagnosticRules lists every rule, in the order they are evaluated.
var DiagnosticRules = []string{
	RuleCloseDatePassed, RuleCloseSoonEarlyStage, RuleNoCloseDate, RuleNoRecentActivity,
	RuleNoNextStep, RuleOverdueFollowUp, RuleProbabilityMismatch, RuleMissingPrimaryContact,
}

// Thresholds, in days unless stated.
const (
	StaleActivityDays     = 14 // no logged activity for this long: medium
	VeryStaleActivityDays = 30 // ...and for this long: high
	CloseSoonDays         = 14 // early-stage deal closing within this window
	CloseVerySoonDays     = 7  // ...within this one: high
	ProbabilityGapPoints  = 30 // |probability - stage default| at or above this
)

// Severity levels, highest first.
const (
	SeverityHigh   = "high"
	SeverityMedium = "medium"
	SeverityLow    = "low"
)

func severityRank(s string) int {
	switch s {
	case SeverityHigh:
		return 0
	case SeverityMedium:
		return 1
	default:
		return 2
	}
}

// DealFacts is everything the rules read about one deal.
type DealFacts struct {
	ID          string
	Name        string
	Account     string
	AccountID   string
	Owner       string
	Stage       string
	Probability int
	// StageDefault is the stage's configured default probability
	// (Settings → Sales setup); nil uses the built-in default.
	StageDefault *int
	Amount      float64
	Currency    string
	CloseDate   *time.Time
	CreatedAt   time.Time
	UpdatedAt   time.Time
	// LastActivityAt is the latest logged (not planned, not cancelled)
	// activity on the deal; nil when there is none.
	LastActivityAt *time.Time
	// PlannedCount counts planned activities on the deal; NextDueAt is the
	// earliest of them due now or later, OverdueCount those already past due.
	PlannedCount int
	NextDueAt    *time.Time
	OverdueCount int
	// Contacts on the deal's account, and whether any is marked primary.
	AccountContacts   int
	HasPrimaryContact bool
}

// Open reports whether the deal is still in play.
func (f DealFacts) Open() bool {
	return f.Stage != models.DealStageWon && f.Stage != models.DealStageLost
}

// Finding is one rule that fired for one deal.
type Finding struct {
	Rule     string
	Severity string
	Title    string
	Reason   string
	Action   string
	Deal     DealFacts
}

// Map renders the finding in the /ai/suggestions shape. type/title/deal_id/
// account/stage/priority are the fields the endpoint always returned; the rest
// are additive.
func (f Finding) Map() map[string]any {
	out := map[string]any{
		"type": f.Rule, "rule": f.Rule, "title": f.Title, "reason": f.Reason, "action": f.Action,
		"severity": f.Severity, "priority": f.Severity,
		"deal_id": f.Deal.ID, "deal_name": f.Deal.Name, "account": f.Deal.Account, "account_id": f.Deal.AccountID,
		"stage": f.Deal.Stage, "owner": f.Deal.Owner, "amount": f.Deal.Amount, "currency": f.Deal.Currency,
		"probability": f.Deal.Probability, "close_date": nil,
	}
	if f.Deal.CloseDate != nil {
		out["close_date"] = f.Deal.CloseDate.Format("2006-01-02")
	}
	return out
}

func daysBetween(from, to time.Time) int {
	return int(math.Floor(to.Sub(from).Hours() / 24))
}

func dayOf(t time.Time) time.Time {
	y, m, d := t.UTC().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

func plural(n int, unit string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", unit)
	}
	if strings.HasSuffix(unit, "y") && !strings.HasSuffix(unit, "ay") {
		return fmt.Sprintf("%d %sies", n, strings.TrimSuffix(unit, "y"))
	}
	return fmt.Sprintf("%d %ss", n, unit)
}

// Diagnose runs every rule against one deal. Closed deals have no findings.
func Diagnose(f DealFacts, now time.Time) []Finding {
	if !f.Open() {
		return nil
	}
	var out []Finding
	add := func(rule, sev, title, reason, action string) {
		out = append(out, Finding{Rule: rule, Severity: sev, Title: title, Reason: reason, Action: action, Deal: f})
	}
	today := dayOf(now)
	early := f.Stage == models.DealStageLead || f.Stage == models.DealStageQualified
	late := f.Stage == models.DealStageProposal || f.Stage == models.DealStageNegotiation

	// Close date.
	if f.CloseDate == nil {
		add(RuleNoCloseDate, SeverityLow, "No expected close date: "+f.Name,
			"The deal has no expected close date, so it is left out of every forecast.",
			"Set an expected close date.")
	} else {
		close := dayOf(*f.CloseDate)
		switch days := daysBetween(today, close); {
		case days < 0:
			add(RuleCloseDatePassed, SeverityHigh, "Close date passed: "+f.Name,
				fmt.Sprintf("The expected close date %s passed %s ago and the deal is still in %s.",
					close.Format("2006-01-02"), plural(-days, "day"), f.Stage),
				"Agree a new close date with the buyer, or mark the deal lost.")
		case early && days <= CloseSoonDays:
			sev := SeverityMedium
			if days <= CloseVerySoonDays {
				sev = SeverityHigh
			}
			add(RuleCloseSoonEarlyStage, sev, "Closing soon but still early: "+f.Name,
				fmt.Sprintf("The deal is expected to close in %s (%s) but is still in %s.",
					plural(days, "day"), close.Format("2006-01-02"), f.Stage),
				"Move it forward this week or push the close date out.")
		}
	}

	// Activity recency. With nothing logged, the clock starts at creation.
	ref, what := f.CreatedAt, "created"
	if f.LastActivityAt != nil {
		ref, what = *f.LastActivityAt, "last logged activity"
	}
	if idle := daysBetween(ref, now); idle >= StaleActivityDays {
		sev := SeverityMedium
		if idle >= VeryStaleActivityDays {
			sev = SeverityHigh
		}
		reason := fmt.Sprintf("No activity in %s (last logged activity %s).", plural(idle, "day"), ref.UTC().Format("2006-01-02"))
		if what == "created" {
			reason = fmt.Sprintf("No activity has been logged since the deal was created %s ago.", plural(idle, "day"))
		}
		add(RuleNoRecentActivity, sev, "No recent activity: "+f.Name, reason, "Log a call or meeting with the buyer.")
	}

	// Next step.
	if f.OverdueCount > 0 {
		add(RuleOverdueFollowUp, SeverityMedium, "Overdue follow-up: "+f.Name,
			fmt.Sprintf("%s planned on this deal %s past due.", plural(f.OverdueCount, "activity"), map[bool]string{true: "is", false: "are"}[f.OverdueCount == 1]),
			"Complete or reschedule the overdue follow-up.")
	}
	if f.PlannedCount == 0 {
		sev := SeverityLow
		if late {
			sev = SeverityMedium
		}
		add(RuleNoNextStep, sev, "No next step: "+f.Name,
			fmt.Sprintf("Nothing is planned on this %s-stage deal.", f.Stage),
			"Plan the next activity with a due date.")
	}

	// Probability against stage.
	if def, ok := stageProbability(f.Stage); ok {
		if f.StageDefault != nil {
			def = *f.StageDefault
		}
		if gap := f.Probability - def; gap >= ProbabilityGapPoints || -gap >= ProbabilityGapPoints {
			dir := "high"
			if gap < 0 {
				dir = "low"
			}
			add(RuleProbabilityMismatch, SeverityLow, "Probability out of line with stage: "+f.Name,
				fmt.Sprintf("Probability %d%% is %s for a %s-stage deal (the stage default is %d%%).", f.Probability, dir, f.Stage, def),
				"Check the stage and the probability agree.")
		}
	}

	// Primary contact.
	switch {
	case f.AccountID == "":
		add(RuleMissingPrimaryContact, SeverityLow, "No account linked: "+f.Name,
			"The deal is not linked to an account, so it has no contacts.",
			"Link the deal to its account.")
	case f.AccountContacts == 0:
		sev := SeverityLow
		if late {
			sev = SeverityMedium
		}
		add(RuleMissingPrimaryContact, sev, "No contacts on account: "+f.Name,
			fmt.Sprintf("The account %q has no contacts.", f.Account),
			"Add the buyer as a contact and mark them primary.")
	case !f.HasPrimaryContact:
		add(RuleMissingPrimaryContact, SeverityLow, "No primary contact: "+f.Name,
			fmt.Sprintf("None of the %s on %q is marked primary.", plural(f.AccountContacts, "contact"), f.Account),
			"Mark the main buyer as the primary contact.")
	}
	return out
}

// stageProbability is stageDefaultProbability for the open stages only;
// an unknown stage has no default to compare against.
func stageProbability(stage string) (int, bool) {
	switch stage {
	case models.DealStageLead, models.DealStageQualified, models.DealStageProposal, models.DealStageNegotiation:
		return stageDefaultProbability(stage), true
	}
	return 0, false
}

// SortFindings orders by severity, then deal amount (largest first), then
// deal and rule for a stable order.
func SortFindings(fs []Finding) {
	sort.SliceStable(fs, func(i, j int) bool {
		a, b := fs[i], fs[j]
		if ra, rb := severityRank(a.Severity), severityRank(b.Severity); ra != rb {
			return ra < rb
		}
		if a.Deal.Amount != b.Deal.Amount {
			return a.Deal.Amount > b.Deal.Amount
		}
		if a.Deal.ID != b.Deal.ID {
			return a.Deal.ID < b.Deal.ID
		}
		return a.Rule < b.Rule
	})
}

// MaxDiagnosedDeals bounds how many open deals one list call examines.
const MaxDiagnosedDeals = 500

// DealFactsFor loads the facts the rules need. scope is the enforced owner
// scope ("" = every owner), applied exactly as ListDeals applies it. With
// dealID set it returns that one deal (open or closed) or pgx.ErrNoRows;
// without, the open deals in scope, largest first, up to MaxDiagnosedDeals.
func (r *Repository) DealFactsFor(ctx context.Context, scope, dealID string) ([]DealFacts, error) {
	where := []string{"1=1"}
	args := []any{}
	i := 1
	where, args = applyScope(ListOpts{ScopeOwner: scope}, "d.owner", where, args, &i)
	if dealID != "" {
		where = append(where, fmt.Sprintf("d.id::text = $%d", i))
		args = append(args, dealID)
		i++
	} else {
		where = append(where, "d.stage NOT IN ('won','lost')")
	}
	args = append(args, MaxDiagnosedDeals)
	rows, err := r.db(ctx).Query(ctx, `
		SELECT d.id::text, d.name, d.account_name, COALESCE(d.account_id::text, ''), d.owner, d.stage,
		       d.probability, d.amount::float8, d.currency, d.close_date::timestamptz, d.created_at, d.updated_at,
		       la.last_at, COALESCE(pa.planned, 0), pa.next_due, COALESCE(pa.overdue, 0),
		       COALESCE(pc.contacts, 0), COALESCE(pc.has_primary, false)
		  FROM crm_deals d
		  LEFT JOIN LATERAL (
		        SELECT MAX(a.occurred_at) AS last_at FROM crm_activities a
		         WHERE a.deal_id = d.id AND a.status NOT IN ('planned', 'cancelled')) la ON true
		  LEFT JOIN LATERAL (
		        SELECT COUNT(*)::int AS planned,
		               MIN(a.due_at) FILTER (WHERE a.due_at >= NOW()) AS next_due,
		               (COUNT(*) FILTER (WHERE a.due_at < NOW()))::int AS overdue
		          FROM crm_activities a WHERE a.deal_id = d.id AND a.status = 'planned') pa ON true
		  LEFT JOIN LATERAL (
		        SELECT COUNT(*)::int AS contacts, bool_or(c.is_primary) AS has_primary
		          FROM crm_contacts c WHERE c.account_id = d.account_id AND c.status <> 'inactive') pc ON true
		 WHERE `+strings.Join(where, " AND ")+`
		 ORDER BY d.amount DESC, d.id
		 LIMIT $`+fmt.Sprint(i), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DealFacts
	for rows.Next() {
		var f DealFacts
		if err := rows.Scan(&f.ID, &f.Name, &f.Account, &f.AccountID, &f.Owner, &f.Stage,
			&f.Probability, &f.Amount, &f.Currency, &f.CloseDate, &f.CreatedAt, &f.UpdatedAt,
			&f.LastActivityAt, &f.PlannedCount, &f.NextDueAt, &f.OverdueCount,
			&f.AccountContacts, &f.HasPrimaryContact); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if dealID != "" && len(out) == 0 {
		return nil, pgx.ErrNoRows
	}
	return out, nil
}

// DealDiagnostics loads the deals in scope (or the one deal) and runs the
// rules, sorted by severity. limit caps the findings returned (0 = all).
func (r *Repository) DealDiagnostics(ctx context.Context, scope, dealID string, now time.Time, limit int) ([]Finding, int, error) {
	facts, err := r.DealFactsFor(ctx, scope, dealID)
	if err != nil {
		return nil, 0, err
	}
	settings, err := r.stageSettingMap(ctx)
	if err != nil {
		return nil, 0, err
	}
	var all []Finding
	for _, f := range facts {
		if st, ok := settings[f.Stage]; ok && st.Open {
			def := st.Probability
			f.StageDefault = &def
		}
		all = append(all, Diagnose(f, now)...)
	}
	SortFindings(all)
	if limit > 0 && len(all) > limit {
		all = all[:limit]
	}
	return all, len(facts), nil
}
