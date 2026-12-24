package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Event types Finance publishes on iag.finance (docs/EVENT_CONTRACT.md there).
const (
	CreditHoldType     = "finance.customer.credit_hold"
	CreditReleasedType = "finance.customer.credit_released"
)

// The two things that can hold a customer. Finance keeps them apart and lifting
// one never lifts the other, so each is stored on its own row.
const (
	CreditSourceDunning     = "dunning"
	CreditSourceCreditLimit = "credit_limit"
)

// normSource maps an event's `source` to one of the two known sources. Events
// from before Finance named a source were all dunning holds.
func normSource(s string) string {
	if strings.EqualFold(strings.TrimSpace(s), CreditSourceCreditLimit) {
		return CreditSourceCreditLimit
	}
	return CreditSourceDunning
}

// CreditHold is the Finance credit-hold standing of one customer: on hold while
// ANY source holds. Sources names the sources holding now (never ids).
type CreditHold struct {
	CustomerCode string     `json:"customerCode"`
	CustomerName string     `json:"customerName"`
	OnHold       bool       `json:"onHold"`
	Sources      []string   `json:"sources,omitempty"`
	Reason       string     `json:"reason"`
	HeldBy       string     `json:"heldBy,omitempty"`
	HeldAt       *time.Time `json:"heldAt,omitempty"`
	ReleasedBy   string     `json:"releasedBy,omitempty"`
	ReleasedAt   *time.Time `json:"releasedAt,omitempty"`

	reasons map[string]string // reason per holding source, for the wording
}

func (h CreditHold) holds(source string) bool {
	for _, s := range h.Sources {
		if s == source {
			return true
		}
	}
	return false
}

// OnlyCreditLimit is true when the credit limit is the one thing holding the
// customer: a dunning hold, or both, is never lifted by a per-order override.
func (h CreditHold) OnlyCreditLimit() bool {
	return h.holds(CreditSourceCreditLimit) && !h.holds(CreditSourceDunning)
}

// Name is the customer's name, or its code when Finance sent no name.
func (h CreditHold) Name() string { return h.who() }

func (h CreditHold) who() string {
	if h.CustomerName != "" {
		return h.CustomerName
	}
	return h.CustomerCode
}

func (h CreditHold) dunningReason() string {
	r := strings.TrimSpace(h.reasons[CreditSourceDunning])
	if r == "" {
		r = strings.TrimSpace(h.Reason)
	}
	if r == "" {
		r = "no reason given"
	}
	return strings.TrimRight(r, ". ")
}

// Message is the plain refusal shown to the person placing the order. It says
// what to do for each source holding the customer.
func (h CreditHold) Message() string {
	dun, lim := h.holds(CreditSourceDunning), h.holds(CreditSourceCreditLimit)
	switch {
	case dun && lim:
		return fmt.Sprintf("%s is on credit hold with Finance: %s, and is over its credit limit. Ask Finance to release the hold and for a credit override for this order.", h.who(), h.dunningReason())
	case lim:
		return fmt.Sprintf("%s is over its credit limit; ask Finance for a credit override for this order.", h.who())
	}
	return fmt.Sprintf("%s is on credit hold with Finance: %s. Ask Finance to release it.", h.who(), h.dunningReason())
}

// WarningMessage is the calm note shown while a quote is being prepared: the
// quote is allowed, only signing waits for Finance.
func (h CreditHold) WarningMessage() string {
	dun, lim := h.holds(CreditSourceDunning), h.holds(CreditSourceCreditLimit)
	switch {
	case dun && lim:
		return fmt.Sprintf("%s is on credit hold with Finance: %s, and is over its credit limit. The quote can be prepared, but it can't be signed until Finance releases the hold and gives a credit override for this order.", h.who(), h.dunningReason())
	case lim:
		return fmt.Sprintf("%s is over its credit limit. The quote can be prepared, but it can't be signed until Finance gives a credit override for this order.", h.who())
	}
	return fmt.Sprintf("%s is on credit hold with Finance: %s. The quote can be prepared, but it can't be signed until Finance releases the hold.", h.who(), h.dunningReason())
}

func normCode(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }

// episodeOf reads the counter from `<type>:<entityId>:<code>:<episode>`.
func episodeOf(eventID string) (int, bool) {
	i := strings.LastIndex(eventID, ":")
	if i < 0 {
		return 0, false
	}
	n, err := strconv.Atoi(eventID[i+1:])
	return n, err == nil && n > 0
}

// creditEvent is one Finance hold or release, parsed.
type creditEvent struct {
	ID, Code, Name, Source, Reason, By string
	Hold                               bool
	At                                 time.Time
	Episode                            int
	OnHold                             *bool // the customer's overall standing after the event, when sent
}

// ApplyFinanceCreditEvent records a Finance hold or release and reports
// whether the stored state changed.
//
// Holds are kept per (customer, source) and the customer is held while any
// source holds. Finance numbers every hold and release of a customer, both
// sources together, from one counter, so an event is applied only when its
// episode is higher than the highest already seen for that customer; a late or
// repeated event is ignored. When the event carries `onHold` (the overall
// standing after it) and the per-source rows disagree, `onHold` wins.
//
// One exception for events from before Finance sent `onHold`: a release then
// carried the episode of the hold it ended, so a release with no `onHold` is
// also applied when it equals that source's own current episode and the source
// is still held.
func (r *Repository) ApplyFinanceCreditEvent(ctx context.Context, eventID, eventType string, data map[string]any) (bool, error) {
	if r.pool == nil {
		return false, nil
	}
	if eventType != CreditHoldType && eventType != CreditReleasedType {
		return false, nil
	}
	str := func(k string) string { v, _ := data[k].(string); return v }
	ev := creditEvent{ID: eventID, Code: normCode(str("customerCode")), Name: str("customerName"), Source: normSource(str("source")),
		Reason: str("reason"), Hold: eventType == CreditHoldType}
	if oh, ok := data["onHold"].(bool); ok {
		ev.OnHold = &oh
	}
	atKey := "releasedAt"
	ev.By = str("releasedBy")
	if ev.Hold {
		atKey, ev.By = "heldAt", str("heldBy")
	}
	return r.applyCreditEvent(ctx, ev, str(atKey))
}

func (r *Repository) applyCreditEvent(ctx context.Context, ev creditEvent, atText string) (bool, error) {
	n, ok := episodeOf(ev.ID)
	if ev.Code == "" || !ok {
		// Malformed: retrying cannot fix it, so drop it rather than block the topic.
		return false, nil
	}
	ev.Episode = n
	if t, err := time.Parse(time.RFC3339, atText); err == nil {
		ev.At = t
	} else {
		ev.At = time.Now().UTC()
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// One writer per customer at a time, so two events cannot both pass the check.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('crm_finance_credit_holds:' || $1))`, ev.Code); err != nil {
		return false, err
	}
	var last int
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(episode), 0) FROM crm_finance_credit_holds WHERE customer_code = $1`, ev.Code).Scan(&last); err != nil {
		return false, err
	}
	apply := ev.Episode > last
	if !apply && !ev.Hold && ev.OnHold == nil && ev.Episode == last {
		// Pre-onHold release: same episode as the hold it ends, for a source still held.
		var held bool
		err := tx.QueryRow(ctx, `SELECT on_hold FROM crm_finance_credit_holds WHERE customer_code = $1 AND source = $2 AND episode = $3`,
			ev.Code, ev.Source, ev.Episode).Scan(&held)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return false, err
		}
		apply = err == nil && held
	}
	if !apply {
		return false, nil
	}
	if ev.Hold {
		_, err = tx.Exec(ctx, `
			INSERT INTO crm_finance_credit_holds
			  (customer_code, source, customer_name, on_hold, reason, held_by, held_at, episode, last_event_id)
			VALUES ($1,$2,$3,TRUE,$4,$5,$6,$7,$8)
			ON CONFLICT (customer_code, source) DO UPDATE
			   SET customer_name = EXCLUDED.customer_name, on_hold = TRUE, reason = EXCLUDED.reason,
			       held_by = EXCLUDED.held_by, held_at = EXCLUDED.held_at, released_at = NULL,
			       episode = EXCLUDED.episode, last_event_id = EXCLUDED.last_event_id, updated_at = NOW()`,
			ev.Code, ev.Source, ev.Name, ev.Reason, ev.By, ev.At, ev.Episode, ev.ID)
	} else {
		_, err = tx.Exec(ctx, `
			INSERT INTO crm_finance_credit_holds
			  (customer_code, source, customer_name, on_hold, reason, released_by, released_at, episode, last_event_id)
			VALUES ($1,$2,$3,FALSE,$4,$5,$6,$7,$8)
			ON CONFLICT (customer_code, source) DO UPDATE
			   SET customer_name = EXCLUDED.customer_name, on_hold = FALSE,
			       released_by = EXCLUDED.released_by, released_at = EXCLUDED.released_at,
			       episode = EXCLUDED.episode, last_event_id = EXCLUDED.last_event_id, updated_at = NOW()`,
			ev.Code, ev.Source, ev.Name, ev.Reason, ev.By, ev.At, ev.Episode, ev.ID)
	}
	if err != nil {
		return false, err
	}
	if ev.OnHold != nil {
		var anyHeld bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM crm_finance_credit_holds WHERE customer_code = $1 AND on_hold)`, ev.Code).Scan(&anyHeld); err != nil {
			return false, err
		}
		switch {
		case !*ev.OnHold && anyHeld:
			// Finance says the customer is clear: nothing may still hold it.
			_, err = tx.Exec(ctx, `
				UPDATE crm_finance_credit_holds SET on_hold = FALSE, released_by = $2, released_at = $3,
				       episode = $4, last_event_id = $5, updated_at = NOW()
				 WHERE customer_code = $1 AND on_hold`, ev.Code, ev.By, ev.At, ev.Episode, ev.ID)
		case *ev.OnHold && !anyHeld:
			// Finance says the customer is held but this event only lifted a
			// source: the other source holds, though we missed its hold.
			other := CreditSourceDunning
			if ev.Source == CreditSourceDunning {
				other = CreditSourceCreditLimit
			}
			_, err = tx.Exec(ctx, `
				INSERT INTO crm_finance_credit_holds
				  (customer_code, source, customer_name, on_hold, reason, held_by, held_at, episode, last_event_id)
				VALUES ($1,$2,$3,TRUE,'','Finance',$4,$5,$6)
				ON CONFLICT (customer_code, source) DO UPDATE
				   SET on_hold = TRUE, held_at = EXCLUDED.held_at, released_at = NULL,
				       episode = EXCLUDED.episode, last_event_id = EXCLUDED.last_event_id, updated_at = NOW()`,
				ev.Code, other, ev.Name, ev.At, ev.Episode, ev.ID)
		}
		if err != nil {
			return false, err
		}
	}
	return true, tx.Commit(ctx)
}

const creditHoldCols = `customer_code, customer_name, source, on_hold, reason, held_by, held_at, released_by, released_at`

// foldHolds turns per-source rows into one CreditHold per customer, most
// recently held first. A customer is on hold while any row holds.
func foldHolds(rows pgx.Rows) ([]CreditHold, error) {
	defer rows.Close()
	byCode := map[string]*CreditHold{}
	var order []string
	for rows.Next() {
		var (
			code, name, source, reason, heldBy, relBy string
			onHold                                    bool
			heldAt, relAt                             *time.Time
		)
		if err := rows.Scan(&code, &name, &source, &onHold, &reason, &heldBy, &heldAt, &relBy, &relAt); err != nil {
			return nil, err
		}
		h := byCode[code]
		if h == nil {
			h = &CreditHold{CustomerCode: code, reasons: map[string]string{}}
			byCode[code] = h
			order = append(order, code)
		}
		if name != "" {
			h.CustomerName = name
		}
		if onHold {
			h.OnHold = true
			h.Sources = append(h.Sources, source)
			h.reasons[source] = reason
			if h.HeldAt == nil || (heldAt != nil && heldAt.After(*h.HeldAt)) {
				h.HeldAt, h.HeldBy = heldAt, heldBy
			}
		} else if relAt != nil && (h.ReleasedAt == nil || relAt.After(*h.ReleasedAt)) {
			h.ReleasedAt, h.ReleasedBy = relAt, relBy
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]CreditHold, 0, len(order))
	for _, code := range order {
		h := byCode[code]
		sort.Strings(h.Sources) // credit_limit before dunning, stable for callers
		if h.OnHold {
			h.ReleasedBy, h.ReleasedAt = "", nil
			if r := h.reasons[CreditSourceDunning]; strings.TrimSpace(r) != "" {
				h.Reason = r
			} else {
				h.Reason = h.reasons[CreditSourceCreditLimit]
			}
		}
		out = append(out, *h)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i].HeldAt, out[j].HeldAt
		switch {
		case a == nil || b == nil:
			return a != nil && b == nil
		case !a.Equal(*b):
			return a.After(*b)
		}
		return out[i].CustomerCode < out[j].CustomerCode
	})
	return out, nil
}

// CreditHoldFor returns a customer's standing; an unknown code is simply
// "not on hold" (Finance has never held it).
func (r *Repository) CreditHoldFor(ctx context.Context, code string) (CreditHold, error) {
	code = normCode(code)
	if r.pool == nil {
		return CreditHold{CustomerCode: code}, nil
	}
	rows, err := r.pool.Query(ctx, `SELECT `+creditHoldCols+` FROM crm_finance_credit_holds WHERE customer_code = $1 ORDER BY updated_at`, code)
	if err != nil {
		return CreditHold{}, err
	}
	hs, err := foldHolds(rows)
	if err != nil {
		return CreditHold{}, err
	}
	if len(hs) == 0 {
		return CreditHold{CustomerCode: code}, nil
	}
	return hs[0], nil
}

// ListCreditHolds lists customers currently on hold.
func (r *Repository) ListCreditHolds(ctx context.Context) ([]CreditHold, error) {
	if r.pool == nil {
		return []CreditHold{}, nil
	}
	rows, err := r.pool.Query(ctx, `SELECT `+creditHoldCols+` FROM crm_finance_credit_holds WHERE on_hold ORDER BY updated_at`)
	if err != nil {
		return nil, err
	}
	return foldHolds(rows)
}

// CreditHoldForAccount finds a hold that blocks an order for the account: the
// Finance customer ref on the CRM account, looked up by id or else by name.
// Accounts with no Finance customer ref cannot be held. found is false when
// nothing blocks.
func (r *Repository) CreditHoldForAccount(ctx context.Context, accountID, accountName string) (CreditHold, bool, error) {
	if r.pool == nil {
		return CreditHold{}, false, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT h.customer_code, h.customer_name, h.source, h.on_hold, h.reason, h.held_by, h.held_at, h.released_by, h.released_at
		  FROM crm_finance_credit_holds h
		  JOIN crm_accounts a ON UPPER(BTRIM(a.finance_customer_ref)) = h.customer_code
		 WHERE h.on_hold AND COALESCE(a.finance_customer_ref, '') <> ''
		   AND (a.id::text = NULLIF($1,'') OR (NULLIF($1,'') IS NULL AND LOWER(a.name) = LOWER(BTRIM($2))))
		 ORDER BY h.updated_at`, accountID, accountName)
	if err != nil {
		return CreditHold{}, false, err
	}
	hs, err := foldHolds(rows)
	if err != nil || len(hs) == 0 {
		return CreditHold{}, false, err
	}
	return hs[0], true, nil
}
