package store

import (
	"context"
	"encoding/json"
	"strings"
	"time"
)

// PushSubscription is one browser that receives alerts.
type PushSubscription struct {
	Endpoint       string
	UserID         string
	Email          string
	ApprovesQuotes bool
	P256dh         string
	Auth           string
	UserAgent      string
}

// pushFresh is how recently a browser must have been in the app to be sent
// anything. The app re-registers on every visit; someone who has left, or lost
// access, cannot, so their alerts stop.
const pushFresh = `updated_at > NOW() - INTERVAL '14 days'`

// PushKeys returns the stored key pair; publicKey is "" when there is none.
func (r *Repository) PushKeys(ctx context.Context) (publicKey, privateKey string, err error) {
	var sealed string
	rows, err := r.pool.Query(ctx, `SELECT public_key, private_key FROM crm_push_keys WHERE id = 1`)
	if err != nil {
		return "", "", err
	}
	defer rows.Close()
	if !rows.Next() {
		return "", "", rows.Err()
	}
	if err := rows.Scan(&publicKey, &sealed); err != nil {
		return "", "", err
	}
	privateKey, err = r.openToken(sealed)
	return publicKey, privateKey, err
}

// AddPushKeys stores a key pair unless one is there already (another copy of
// the service may have got in first); read PushKeys afterwards.
func (r *Repository) AddPushKeys(ctx context.Context, publicKey, privateKey string) error {
	sealed, err := r.sealToken(privateKey)
	if err != nil {
		return err
	}
	_, err = r.pool.Exec(ctx, `INSERT INTO crm_push_keys (id, public_key, private_key)
		VALUES (1, $1, $2) ON CONFLICT (id) DO NOTHING`, publicKey, sealed)
	return err
}

// ReplacePushKeys swaps a key pair that can no longer be opened (the secret it
// was sealed with changed). Subscriptions belong to the old pair, so they go
// too; browsers subscribe again on the next visit.
func (r *Repository) ReplacePushKeys(ctx context.Context, oldPublic, publicKey, privateKey string) error {
	sealed, err := r.sealToken(privateKey)
	if err != nil {
		return err
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `UPDATE crm_push_keys SET public_key = $2, private_key = $3, created_at = NOW()
		WHERE id = 1 AND public_key = $1`, oldPublic, publicKey, sealed)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 1 {
		if _, err := tx.Exec(ctx, `DELETE FROM crm_push_subscriptions`); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// SavePushSubscription registers a browser for one person. The endpoint is the
// browser, so the next person to sign in on it takes it over.
func (r *Repository) SavePushSubscription(ctx context.Context, s PushSubscription) error {
	_, err := r.pool.Exec(ctx, `INSERT INTO crm_push_subscriptions
		(endpoint, user_id, email, approves_quotes, p256dh, auth, user_agent)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (endpoint) DO UPDATE SET user_id = EXCLUDED.user_id, email = EXCLUDED.email,
			approves_quotes = EXCLUDED.approves_quotes, p256dh = EXCLUDED.p256dh, auth = EXCLUDED.auth,
			user_agent = EXCLUDED.user_agent, updated_at = NOW()`,
		s.Endpoint, s.UserID, strings.ToLower(strings.TrimSpace(s.Email)), s.ApprovesQuotes, s.P256dh, s.Auth, s.UserAgent)
	return err
}

// DeletePushSubscription forgets one of a person's browsers.
func (r *Repository) DeletePushSubscription(ctx context.Context, userID, endpoint string) error {
	_, err := r.pool.Exec(ctx, `DELETE FROM crm_push_subscriptions WHERE endpoint = $1 AND user_id = $2`, endpoint, userID)
	return err
}

// DropPushEndpoint forgets a browser its push service says is gone.
func (r *Repository) DropPushEndpoint(ctx context.Context, endpoint string) error {
	_, err := r.pool.Exec(ctx, `DELETE FROM crm_push_subscriptions WHERE endpoint = $1`, endpoint)
	return err
}

func (r *Repository) pushSubscriptions(ctx context.Context, where string, arg any) ([]PushSubscription, error) {
	rows, err := r.pool.Query(ctx, `SELECT endpoint, user_id, email, approves_quotes, p256dh, auth, user_agent
		FROM crm_push_subscriptions WHERE `+pushFresh+` AND `+where+` ORDER BY updated_at DESC LIMIT 200`, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PushSubscription
	for rows.Next() {
		var s PushSubscription
		if err := rows.Scan(&s.Endpoint, &s.UserID, &s.Email, &s.ApprovesQuotes, &s.P256dh, &s.Auth, &s.UserAgent); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// PushSubscriptionsForUser is one signed-in person's browsers.
func (r *Repository) PushSubscriptionsForUser(ctx context.Context, userID string) ([]PushSubscription, error) {
	return r.pushSubscriptions(ctx, `user_id = $1`, userID)
}

// PushSubscriptionsForOwner is the browsers of a record's owner (an email).
func (r *Repository) PushSubscriptionsForOwner(ctx context.Context, owner string) ([]PushSubscription, error) {
	owner = strings.ToLower(strings.TrimSpace(owner))
	if owner == "" {
		return nil, nil
	}
	return r.pushSubscriptions(ctx, `email = $1`, owner)
}

// PushSubscriptionsForQuoteApprovers is everyone who may approve a quote,
// except the person asking.
func (r *Repository) PushSubscriptionsForQuoteApprovers(ctx context.Context, exceptEmail string) ([]PushSubscription, error) {
	return r.pushSubscriptions(ctx, `approves_quotes AND email <> $1`, strings.ToLower(strings.TrimSpace(exceptEmail)))
}

// DueReminder is a follow-up whose time has come.
type DueReminder struct {
	Kind   string // activity or lead
	Owner  string
	Title  string // the activity's subject or the lead's name
	Ref    string // the lead's number; "" for an activity
	Detail string // the company
}

// ClaimDueReminders returns follow-ups that came due in the last 12 hours and
// marks them announced. Only follow-ups whose owner has a browser registered
// are claimed. A due time of midnight UTC means "that day" with no hour (the
// lead form takes a date only), so it is announced at 05:00 UTC, 8 in the
// morning in Kampala, not in the middle of the night.
func (r *Repository) ClaimDueReminders(ctx context.Context) ([]DueReminder, error) {
	rows, err := r.pool.Query(ctx, `
		WITH due AS (
			SELECT 'activity' AS kind, id, due_at, owner, subject AS title, '' AS ref, COALESCE(account_name, '') AS detail
			  FROM crm_activities
			 WHERE due_at > NOW() - INTERVAL '18 hours' AND due_at <= NOW()
			   AND COALESCE(status, '') NOT IN ('done', 'cancelled')
			UNION ALL
			SELECT 'lead', id, next_follow_up_at, owner, name, ref, COALESCE(NULLIF(company, ''), account_name, '')
			  FROM crm_leads
			 WHERE next_follow_up_at > NOW() - INTERVAL '18 hours' AND next_follow_up_at <= NOW()
			   AND status NOT IN ('converted', 'closed')
		), ready AS (
			SELECT *, due_at + CASE WHEN (due_at AT TIME ZONE 'UTC')::time = '00:00' THEN INTERVAL '5 hours' ELSE INTERVAL '0' END AS tell_at
			  FROM due
		), claimed AS (
			INSERT INTO crm_push_reminders (kind, record_id, due_at)
			SELECT kind, id, due_at FROM ready
			 WHERE tell_at <= NOW() AND tell_at > NOW() - INTERVAL '12 hours'
			   AND EXISTS (SELECT 1 FROM crm_push_subscriptions s WHERE s.email = lower(ready.owner) AND s.`+pushFresh+`)
			ON CONFLICT DO NOTHING
			RETURNING kind, record_id, due_at
		)
		SELECT d.kind, d.owner, d.title, d.ref, d.detail
		  FROM claimed c JOIN due d ON d.kind = c.kind AND d.id = c.record_id AND d.due_at = c.due_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DueReminder
	for rows.Next() {
		var d DueReminder
		if err := rows.Scan(&d.Kind, &d.Owner, &d.Title, &d.Ref, &d.Detail); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// FXDay is one day's market rates: units of each currency per 1 USD.
type FXDay struct {
	Date     time.Time
	Provider string
	USDRates map[string]float64
}

// LatestFXDay is the newest stored day no older than maxAge days; Date is zero
// when there is none.
func (r *Repository) LatestFXDay(ctx context.Context, maxAgeDays int) (FXDay, error) {
	var d FXDay
	rows, err := r.pool.Query(ctx, `SELECT rate_date, provider, usd_rates FROM crm_fx_daily
		WHERE rate_date >= (NOW() AT TIME ZONE 'UTC')::date - $1::int ORDER BY rate_date DESC LIMIT 1`, maxAgeDays)
	if err != nil {
		return d, err
	}
	defer rows.Close()
	if !rows.Next() {
		return d, rows.Err()
	}
	var raw []byte
	if err := rows.Scan(&d.Date, &d.Provider, &raw); err != nil {
		return d, err
	}
	return d, json.Unmarshal(raw, &d.USDRates)
}

// SaveFXDay stores a day's market rates.
func (r *Repository) SaveFXDay(ctx context.Context, d FXDay) error {
	raw, err := json.Marshal(d.USDRates)
	if err != nil {
		return err
	}
	_, err = r.pool.Exec(ctx, `INSERT INTO crm_fx_daily (rate_date, provider, usd_rates) VALUES ($1, $2, $3::jsonb)
		ON CONFLICT (rate_date) DO UPDATE SET provider = EXCLUDED.provider, usd_rates = EXCLUDED.usd_rates, fetched_at = NOW()`,
		d.Date.UTC().Format("2006-01-02"), d.Provider, string(raw))
	return err
}
