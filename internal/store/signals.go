package store

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Buying and risk signals, computed on read from CRM data.
//
// GET /insights/signals used to read crm_buying_signals, which nothing in the
// service writes — the list was always empty (0009 purged the demo rows). The
// table is left in place but no longer read: the signals below are derived
// from deals, activities, tickets and quotes each time they are asked for, so
// they cannot go stale and need no writer.
//
// Each signal is scoped like the list endpoint of the record it comes from:
// deal signals by deal owner, account signals by account owner, ticket and
// quote signals by their own owner.

// Signal type codes.
const (
	SignalCloseDatePassed   = "close_date_passed"
	SignalDealStalled       = "deal_stalled"
	SignalAccountQuiet      = "account_gone_quiet"
	SignalEngagementUp      = "engagement_up"
	SignalCriticalTicket    = "critical_ticket_open"
	SignalQuoteOut          = "quote_awaiting_signature"
	SignalQuoteExpired      = "quote_expired_unsigned"
	SignalKindRisk          = "risk"
	SignalKindBuying        = "buying"
	StalledDealDays         = 30
	VeryStalledDealDays     = 60
	QuietAccountDays        = 30
	VeryQuietAccountDays    = 60
	EngagementWindowDays    = 7
	EngagementMinActivities = 3
	QuoteExpiringDays       = 7
)

// Signal is one computed signal.
type Signal struct {
	ID         string
	Type       string
	Kind       string
	Strength   string
	AccountID  string
	Account    string
	DealID     string
	DealName   string
	Label      string
	Reason     string
	Action     string
	ObservedAt time.Time
}

// Map renders the signal in the /insights/signals shape. id, account_id,
// account, signal, strength, action and observed_at are the fields the
// endpoint has always returned; type, kind, reason, deal_id and deal_name are
// additive. "signal" is a readable label (the client shows it as is); "type"
// is the stable code.
func (s Signal) Map() map[string]any {
	return map[string]any{
		"id": s.ID, "account_id": s.AccountID, "account": s.Account, "signal": s.Label,
		"strength": s.Strength, "action": s.Action, "observed_at": s.ObservedAt,
		"type": s.Type, "kind": s.Kind, "reason": s.Reason, "deal_id": s.DealID, "deal_name": s.DealName,
	}
}

// DealSignals derives the deal-level signals for one open deal.
func DealSignals(f DealFacts, now time.Time) []Signal {
	if !f.Open() {
		return nil
	}
	var out []Signal
	base := Signal{AccountID: f.AccountID, Account: f.Account, DealID: f.ID, DealName: f.Name, Kind: SignalKindRisk}
	if f.CloseDate != nil {
		if days := daysBetween(dayOf(*f.CloseDate), dayOf(now)); days > 0 {
			s := base
			s.ID, s.Type, s.Strength = SignalCloseDatePassed+":"+f.ID, SignalCloseDatePassed, SeverityHigh
			s.Label = "Close date slipped: " + f.Name
			s.Reason = fmt.Sprintf("Expected to close %s, %s ago; still in %s.", f.CloseDate.UTC().Format("2006-01-02"), plural(days, "day"), f.Stage)
			s.Action = "Agree a new close date with the buyer, or mark the deal lost."
			s.ObservedAt = dayOf(*f.CloseDate)
			out = append(out, s)
		}
	}
	// Stalled: neither the deal nor any activity on it has moved. Without a
	// stage history (main has none) the last update is the best proxy for
	// the last stage change.
	last := f.UpdatedAt
	if f.LastActivityAt != nil && f.LastActivityAt.After(last) {
		last = *f.LastActivityAt
	}
	if idle := daysBetween(last, now); idle >= StalledDealDays {
		s := base
		s.ID, s.Type, s.Strength = SignalDealStalled+":"+f.ID, SignalDealStalled, SeverityMedium
		if idle >= VeryStalledDealDays {
			s.Strength = SeverityHigh
		}
		s.Label = "Stalled in " + f.Stage + ": " + f.Name
		s.Reason = fmt.Sprintf("No update and no logged activity in %s.", plural(idle, "day"))
		s.Action = "Contact the buyer to restart the deal, or close it out."
		s.ObservedAt = last
		out = append(out, s)
	}
	return out
}

// AccountFacts is what the account-level signals read.
type AccountFacts struct {
	ID             string
	Name           string
	CreatedAt      time.Time
	OpenDeals      int
	LastActivityAt *time.Time
	RecentCount    int // logged activities in the last EngagementWindowDays
}

// AccountSignals derives the account-level signals.
func AccountSignals(a AccountFacts, now time.Time) []Signal {
	var out []Signal
	base := Signal{AccountID: a.ID, Account: a.Name}
	if a.OpenDeals > 0 {
		ref := a.CreatedAt
		if a.LastActivityAt != nil {
			ref = *a.LastActivityAt
		}
		if idle := daysBetween(ref, now); idle >= QuietAccountDays {
			s := base
			s.ID, s.Type, s.Kind, s.Strength = SignalAccountQuiet+":"+a.ID, SignalAccountQuiet, SignalKindRisk, SeverityMedium
			if idle >= VeryQuietAccountDays {
				s.Strength = SeverityHigh
			}
			s.Label = "Account gone quiet"
			if a.LastActivityAt == nil {
				s.Reason = fmt.Sprintf("No activity logged since the account was created %s ago, with %s open.", plural(idle, "day"), plural(a.OpenDeals, "deal"))
			} else {
				s.Reason = fmt.Sprintf("No activity in %s, with %s open.", plural(idle, "day"), plural(a.OpenDeals, "deal"))
			}
			s.Action = "Schedule a check-in with the account."
			s.ObservedAt = ref
			out = append(out, s)
		}
	}
	if a.RecentCount >= EngagementMinActivities {
		s := base
		s.ID, s.Type, s.Kind, s.Strength = SignalEngagementUp+":"+a.ID, SignalEngagementUp, SignalKindBuying, SeverityMedium
		s.Label = "Engagement up"
		s.Reason = fmt.Sprintf("%s logged in the last %d days.", plural(a.RecentCount, "activity"), EngagementWindowDays)
		if a.OpenDeals > 0 {
			s.Action = "Use the momentum to move the open deal forward."
		} else {
			s.Strength = SeverityLow
			s.Action = "Engagement is up with no open deal: qualify an opportunity."
		}
		if a.LastActivityAt != nil {
			s.ObservedAt = *a.LastActivityAt
		} else {
			s.ObservedAt = now
		}
		out = append(out, s)
	}
	return out
}

// SortSignals orders high strength first, then newest evidence first.
func SortSignals(ss []Signal) {
	sort.SliceStable(ss, func(i, j int) bool {
		if ri, rj := severityRank(ss[i].Strength), severityRank(ss[j].Strength); ri != rj {
			return ri < rj
		}
		if !ss[i].ObservedAt.Equal(ss[j].ObservedAt) {
			return ss[i].ObservedAt.After(ss[j].ObservedAt)
		}
		return ss[i].ID < ss[j].ID
	})
}

// ComputeSignals builds every signal visible to scope ("" = all owners),
// sorted, capped at limit.
func (r *Repository) ComputeSignals(ctx context.Context, scope string, now time.Time, limit int) ([]Signal, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	var out []Signal

	deals, err := r.DealFactsFor(ctx, scope, "")
	if err != nil {
		return nil, err
	}
	for _, d := range deals {
		out = append(out, DealSignals(d, now)...)
	}

	accounts, err := r.accountSignalFacts(ctx, scope)
	if err != nil {
		return nil, err
	}
	for _, a := range accounts {
		out = append(out, AccountSignals(a, now)...)
	}

	tickets, err := r.ticketSignals(ctx, scope)
	if err != nil {
		return nil, err
	}
	out = append(out, tickets...)

	quotes, err := r.quoteSignals(ctx, scope, now)
	if err != nil {
		return nil, err
	}
	out = append(out, quotes...)

	SortSignals(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// scopeWhere is applyScope for a query with no other parameters: the
// enforced owner predicate as $1, or TRUE when the caller is unscoped.
func scopeWhere(scope, col string) (string, []any) {
	if scope == "" {
		return "TRUE", nil
	}
	return col + " = $1", []any{scope}
}

func (r *Repository) accountSignalFacts(ctx context.Context, scope string) ([]AccountFacts, error) {
	where, args := scopeWhere(scope, "a.owner")
	rows, err := r.db(ctx).Query(ctx, fmt.Sprintf(`
		SELECT a.id::text, a.name, a.created_at,
		       (SELECT COUNT(*) FROM crm_deals d WHERE d.account_id = a.id AND d.stage NOT IN ('won','lost'))::int,
		       act.last_at, COALESCE(act.recent, 0)
		  FROM crm_accounts a
		  LEFT JOIN LATERAL (
		        SELECT MAX(x.occurred_at) AS last_at,
		               (COUNT(*) FILTER (WHERE x.occurred_at >= NOW() - make_interval(days => %d)))::int AS recent
		          FROM crm_activities x
		         WHERE x.status NOT IN ('planned','cancelled')
		           AND (x.account_id = a.id OR x.deal_id IN (SELECT d.id FROM crm_deals d WHERE d.account_id = a.id))
		  ) act ON true
		 WHERE %s
		 LIMIT 2000`, EngagementWindowDays, where), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AccountFacts
	for rows.Next() {
		var a AccountFacts
		if err := rows.Scan(&a.ID, &a.Name, &a.CreatedAt, &a.OpenDeals, &a.LastActivityAt, &a.RecentCount); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (r *Repository) ticketSignals(ctx context.Context, scope string) ([]Signal, error) {
	where, args := scopeWhere(scope, "t.owner")
	rows, err := r.db(ctx).Query(ctx, `
		SELECT t.id::text, COALESCE(t.account_id::text, ''), t.account_name, t.subject, t.priority,
		       t.sla_due_at, (t.sla_due_at IS NOT NULL AND t.sla_due_at < NOW()), t.created_at
		  FROM crm_tickets t
		 WHERE t.status IN ('open','in_progress')
		   AND (t.priority = 'P1' OR (t.sla_due_at IS NOT NULL AND t.sla_due_at < NOW()))
		   AND `+where+`
		 ORDER BY t.created_at DESC LIMIT 200`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Signal
	for rows.Next() {
		var id, accountID, account, subject, priority string
		var sla *time.Time
		var breached bool
		var created time.Time
		if err := rows.Scan(&id, &accountID, &account, &subject, &priority, &sla, &breached, &created); err != nil {
			return nil, err
		}
		s := Signal{
			ID: SignalCriticalTicket + ":" + id, Type: SignalCriticalTicket, Kind: SignalKindRisk,
			Strength: SeverityMedium, AccountID: accountID, Account: account,
			Label: "Open " + priority + " ticket: " + subject, ObservedAt: created,
			Action: "Resolve the ticket before it costs the relationship.",
		}
		var why []string
		if priority == "P1" {
			s.Strength = SeverityHigh
			why = append(why, "priority P1")
		}
		if breached && sla != nil {
			why = append(why, "SLA due "+sla.UTC().Format("2006-01-02 15:04")+" UTC has passed")
			s.ObservedAt = *sla
		}
		s.Reason = "Ticket still open: " + strings.Join(why, "; ") + "."
		out = append(out, s)
	}
	return out, rows.Err()
}

func (r *Repository) quoteSignals(ctx context.Context, scope string, now time.Time) ([]Signal, error) {
	where, args := scopeWhere(scope, "q.owner")
	rows, err := r.db(ctx).Query(ctx, `
		SELECT q.id::text, q.ref, COALESCE(q.account_id::text, ''), q.account_name, COALESCE(q.deal_id::text, ''),
		       q.valid_until::timestamptz, q.updated_at
		  FROM crm_quotes q
		 WHERE q.status = 'sent' AND `+where+`
		 ORDER BY q.updated_at DESC LIMIT 200`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Signal
	today := dayOf(now)
	for rows.Next() {
		var id, ref, accountID, account, dealID string
		var validUntil *time.Time
		var updated time.Time
		if err := rows.Scan(&id, &ref, &accountID, &account, &dealID, &validUntil, &updated); err != nil {
			return nil, err
		}
		s := Signal{AccountID: accountID, Account: account, DealID: dealID, ObservedAt: updated}
		days := -1
		if validUntil != nil {
			days = daysBetween(today, dayOf(*validUntil))
		}
		switch {
		case validUntil != nil && days < 0:
			s.ID, s.Type, s.Kind, s.Strength = SignalQuoteExpired+":"+id, SignalQuoteExpired, SignalKindRisk, SeverityMedium
			s.Label = "Quote " + ref + " expired unsigned"
			s.Reason = fmt.Sprintf("Sent, never signed, and valid only until %s.", validUntil.UTC().Format("2006-01-02"))
			s.Action = "Re-issue the quote or find out why it stalled."
		default:
			s.ID, s.Type, s.Kind, s.Strength = SignalQuoteOut+":"+id, SignalQuoteOut, SignalKindBuying, SeverityMedium
			s.Label = "Quote " + ref + " awaiting signature"
			s.Reason = "The buyer has the quote and has not signed yet."
			if validUntil != nil && days <= QuoteExpiringDays {
				s.Strength = SeverityHigh
				s.Reason = fmt.Sprintf("The buyer has the quote; it expires in %s (%s).", plural(days, "day"), validUntil.UTC().Format("2006-01-02"))
			}
			s.Action = "Follow up for the signature."
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
