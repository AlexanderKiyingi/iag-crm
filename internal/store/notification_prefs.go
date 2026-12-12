package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Notification preferences, one row per user (crm_notification_preferences,
// 0023). Only storage: nothing reads them to decide delivery yet. The in-app
// feed (GET /v1/notifications, LiveNotifications in platform.go) is where a
// per-user filter would go, through GetNotificationPreferences.

// NotificationEvents is the fixed event vocabulary, in display order.
var NotificationEvents = []string{
	"deal_assigned", "deal_stage_changed", "deal_won", "deal_lost",
	"follow_up_due", "commission_approved", "commission_paid", "mention",
}

// NotificationChannels says how one event is delivered.
type NotificationChannels struct {
	InApp bool `json:"in_app"`
	Email bool `json:"email"`
}

// NotificationPreferences is the API shape: {"events": {<event>: {...}}}.
type NotificationPreferences struct {
	Events map[string]NotificationChannels `json:"events"`
}

// DefaultNotificationChannels: in-app on, email off.
var DefaultNotificationChannels = NotificationChannels{InApp: true, Email: false}

// DefaultNotificationPreferences is every event at the default.
func DefaultNotificationPreferences() NotificationPreferences {
	p := NotificationPreferences{Events: map[string]NotificationChannels{}}
	for _, e := range NotificationEvents {
		p.Events[e] = DefaultNotificationChannels
	}
	return p
}

// ParseNotificationPreferences decodes a PUT body strictly: unknown top-level
// keys, unknown events, unknown channel keys and non-boolean values are
// ErrInvalidInput. An event or channel left out keeps its default.
func ParseNotificationPreferences(body []byte) (NotificationPreferences, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil || top == nil {
		return NotificationPreferences{}, fmt.Errorf("%w: body must be a JSON object", ErrInvalidInput)
	}
	for k := range top {
		if k != "events" {
			return NotificationPreferences{}, fmt.Errorf("%w: unknown key %q", ErrInvalidInput, k)
		}
	}
	out := DefaultNotificationPreferences()
	raw, ok := top["events"]
	if !ok {
		return NotificationPreferences{}, fmt.Errorf("%w: events is required", ErrInvalidInput)
	}
	var events map[string]json.RawMessage
	if err := json.Unmarshal(raw, &events); err != nil || events == nil {
		return NotificationPreferences{}, fmt.Errorf("%w: events must be an object", ErrInvalidInput)
	}
	known := map[string]bool{}
	for _, e := range NotificationEvents {
		known[e] = true
	}
	names := make([]string, 0, len(events))
	for name := range events {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !known[name] {
			return NotificationPreferences{}, fmt.Errorf("%w: unknown event %q (allowed: %s)",
				ErrInvalidInput, name, strings.Join(NotificationEvents, ", "))
		}
		var ch map[string]json.RawMessage
		if err := json.Unmarshal(events[name], &ch); err != nil || ch == nil {
			return NotificationPreferences{}, fmt.Errorf("%w: events.%s must be an object", ErrInvalidInput, name)
		}
		v := out.Events[name]
		for key, val := range ch {
			var b bool
			if err := json.Unmarshal(val, &b); err != nil {
				return NotificationPreferences{}, fmt.Errorf("%w: events.%s.%s must be a boolean", ErrInvalidInput, name, key)
			}
			switch key {
			case "in_app":
				v.InApp = b
			case "email":
				v.Email = b
			default:
				return NotificationPreferences{}, fmt.Errorf("%w: unknown channel %q in events.%s (allowed: in_app, email)",
					ErrInvalidInput, key, name)
			}
		}
		out.Events[name] = v
	}
	return out, nil
}

// GetNotificationPreferences returns the user's preferences, defaults filled.
func (r *Repository) GetNotificationPreferences(ctx context.Context, userKey string) (NotificationPreferences, error) {
	out := DefaultNotificationPreferences()
	var raw []byte
	err := r.db(ctx).QueryRow(ctx,
		`SELECT prefs FROM crm_notification_preferences WHERE user_key = $1`, userKey).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	var stored NotificationPreferences
	if json.Unmarshal(raw, &stored) == nil {
		for _, e := range NotificationEvents {
			if v, ok := stored.Events[e]; ok {
				out.Events[e] = v
			}
		}
	}
	return out, nil
}

// PutNotificationPreferences replaces the user's preferences.
func (r *Repository) PutNotificationPreferences(ctx context.Context, userKey string, p NotificationPreferences) (NotificationPreferences, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return p, err
	}
	if _, err := r.db(ctx).Exec(ctx, `
		INSERT INTO crm_notification_preferences (user_key, prefs, updated_at)
		VALUES ($1, $2, NOW())
		ON CONFLICT (user_key) DO UPDATE SET prefs = EXCLUDED.prefs, updated_at = NOW()`,
		userKey, raw); err != nil {
		return p, err
	}
	return r.GetNotificationPreferences(ctx, userKey)
}
