package store

import (
	"context"
	"errors"
	"fmt"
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

// CreditHold is the latest known Finance credit-hold state of one customer.
type CreditHold struct {
	CustomerCode string     `json:"customerCode"`
	CustomerName string     `json:"customerName"`
	OnHold       bool       `json:"onHold"`
	Reason       string     `json:"reason"`
	HeldBy       string     `json:"heldBy,omitempty"`
	HeldAt       *time.Time `json:"heldAt,omitempty"`
	ReleasedBy   string     `json:"releasedBy,omitempty"`
	ReleasedAt   *time.Time `json:"releasedAt,omitempty"`
}

// Message is the plain refusal shown to the person placing the order.
func (h CreditHold) Message() string {
	who := h.CustomerName
	if who == "" {
		who = h.CustomerCode
	}
	reason := strings.TrimSpace(h.Reason)
	if reason == "" {
		reason = "no reason given"
	}
	return fmt.Sprintf("%s is on credit hold with Finance: %s. Ask Finance to release it.", who, strings.TrimRight(reason, ". "))
}

// WarningMessage is the calm note shown while a quote is being prepared: the
// quote is allowed, only signing waits for Finance.
func (h CreditHold) WarningMessage() string {
	who := h.CustomerName
	if who == "" {
		who = h.CustomerCode
	}
	reason := strings.TrimSpace(h.Reason)
	if reason == "" {
		reason = "no reason given"
	}
	return fmt.Sprintf("%s is on credit hold with Finance: %s. The quote can be prepared, but it can't be signed until Finance releases the hold.", who, strings.TrimRight(reason, ". "))
}

func normCode(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }

// episodeOf reads the cycle number from `<type>:<entityId>:<code>:<episode>`.
func episodeOf(eventID string) (int, bool) {
	i := strings.LastIndex(eventID, ":")
	if i < 0 {
		return 0, false
	}
	n, err := strconv.Atoi(eventID[i+1:])
	return n, err == nil && n > 0
}

// ApplyFinanceCreditEvent records a Finance hold or release and reports
// whether the stored state changed. Safe against repeats and reordering: a
// hold applies only for a higher episode than stored, a release only for an
// equal or higher one (a release of cycle N lifts hold N; a late hold N after
// release N is stale; a release of an older cycle never lifts a newer hold).
func (r *Repository) ApplyFinanceCreditEvent(ctx context.Context, eventID, eventType string, data map[string]any) (bool, error) {
	if r.pool == nil {
		return false, nil
	}
	if eventType != CreditHoldType && eventType != CreditReleasedType {
		return false, nil
	}
	str := func(k string) string { v, _ := data[k].(string); return v }
	d := struct{ CustomerCode, CustomerName, Reason, HeldBy, HeldAt, ReleasedBy, ReleasedAt string }{
		str("customerCode"), str("customerName"), str("reason"), str("heldBy"), str("heldAt"), str("releasedBy"), str("releasedAt"),
	}
	code := normCode(d.CustomerCode)
	episode, ok := episodeOf(eventID)
	if code == "" || !ok {
		// Malformed: retrying cannot fix it, so drop it rather than block the topic.
		return false, nil
	}
	at := func(s string) time.Time {
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return t
		}
		return time.Now().UTC()
	}
	var tag int64
	if eventType == CreditHoldType {
		t, err := r.pool.Exec(ctx, `
			INSERT INTO crm_finance_credit_holds
			  (customer_code, customer_name, on_hold, reason, held_by, held_at, episode, last_event_id)
			VALUES ($1,$2,TRUE,$3,$4,$5,$6,$7)
			ON CONFLICT (customer_code) DO UPDATE
			   SET customer_name = EXCLUDED.customer_name, on_hold = TRUE, reason = EXCLUDED.reason,
			       held_by = EXCLUDED.held_by, held_at = EXCLUDED.held_at, released_at = NULL,
			       episode = EXCLUDED.episode, last_event_id = EXCLUDED.last_event_id, updated_at = NOW()
			 WHERE EXCLUDED.episode > crm_finance_credit_holds.episode`,
			code, d.CustomerName, d.Reason, d.HeldBy, at(d.HeldAt), episode, eventID)
		if err != nil {
			return false, err
		}
		tag = t.RowsAffected()
	} else {
		t, err := r.pool.Exec(ctx, `
			INSERT INTO crm_finance_credit_holds
			  (customer_code, customer_name, on_hold, reason, released_by, released_at, episode, last_event_id)
			VALUES ($1,$2,FALSE,$3,$4,$5,$6,$7)
			ON CONFLICT (customer_code) DO UPDATE
			   SET customer_name = EXCLUDED.customer_name, on_hold = FALSE,
			       released_by = EXCLUDED.released_by, released_at = EXCLUDED.released_at,
			       episode = EXCLUDED.episode, last_event_id = EXCLUDED.last_event_id, updated_at = NOW()
			 WHERE EXCLUDED.episode >= crm_finance_credit_holds.episode
			   AND (crm_finance_credit_holds.on_hold OR EXCLUDED.episode > crm_finance_credit_holds.episode)`,
			code, d.CustomerName, d.Reason, d.ReleasedBy, at(d.ReleasedAt), episode, eventID)
		if err != nil {
			return false, err
		}
		tag = t.RowsAffected()
	}
	return tag > 0, nil
}

const creditHoldCols = `customer_code, customer_name, on_hold, reason, held_by, held_at, released_by, released_at`

func scanHold(row pgx.Row) (CreditHold, error) {
	var h CreditHold
	err := row.Scan(&h.CustomerCode, &h.CustomerName, &h.OnHold, &h.Reason, &h.HeldBy, &h.HeldAt, &h.ReleasedBy, &h.ReleasedAt)
	return h, err
}

// CreditHoldFor returns a customer's hold state; an unknown code is simply
// "not on hold" (Finance has never held it).
func (r *Repository) CreditHoldFor(ctx context.Context, code string) (CreditHold, error) {
	code = normCode(code)
	if r.pool == nil {
		return CreditHold{CustomerCode: code}, nil
	}
	h, err := scanHold(r.pool.QueryRow(ctx, `SELECT `+creditHoldCols+` FROM crm_finance_credit_holds WHERE customer_code = $1`, code))
	if errors.Is(err, pgx.ErrNoRows) {
		return CreditHold{CustomerCode: code}, nil
	}
	return h, err
}

// ListCreditHolds lists customers currently on hold.
func (r *Repository) ListCreditHolds(ctx context.Context) ([]CreditHold, error) {
	out := []CreditHold{}
	if r.pool == nil {
		return out, nil
	}
	rows, err := r.pool.Query(ctx, `SELECT `+creditHoldCols+` FROM crm_finance_credit_holds WHERE on_hold ORDER BY held_at DESC NULLS LAST, customer_code`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		h, err := scanHold(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// CreditHoldForAccount finds a hold that blocks an order for the account: the
// Finance customer ref on the CRM account, looked up by id or else by name.
// Accounts with no Finance customer ref cannot be held. found is false when
// nothing blocks.
func (r *Repository) CreditHoldForAccount(ctx context.Context, accountID, accountName string) (CreditHold, bool, error) {
	if r.pool == nil {
		return CreditHold{}, false, nil
	}
	h, err := scanHold(r.pool.QueryRow(ctx, `
		SELECT h.customer_code, h.customer_name, h.on_hold, h.reason, h.held_by, h.held_at, h.released_by, h.released_at
		  FROM crm_finance_credit_holds h
		  JOIN crm_accounts a ON UPPER(BTRIM(a.finance_customer_ref)) = h.customer_code
		 WHERE h.on_hold AND COALESCE(a.finance_customer_ref, '') <> ''
		   AND (a.id::text = NULLIF($1,'') OR (NULLIF($1,'') IS NULL AND LOWER(a.name) = LOWER(BTRIM($2))))
		 ORDER BY h.held_at DESC NULLS LAST LIMIT 1`, accountID, accountName))
	if errors.Is(err, pgx.ErrNoRows) {
		return CreditHold{}, false, nil
	}
	if err != nil {
		return CreditHold{}, false, err
	}
	return h, true, nil
}
