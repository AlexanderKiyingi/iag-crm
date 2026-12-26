// Package push sends alerts to people's browsers (Web Push), so they arrive
// with the CRM closed.
package push

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"

	"github.com/iag/crm/backend/internal/store"
)

// Message is what the browser shows. URL is a path in the CRM app.
type Message struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	URL   string `json:"url"`
	Tag   string `json:"tag"`
}

// ErrBadSubscription: what the browser sent is not a push subscription.
var ErrBadSubscription = errors.New("not a valid push subscription")

// pushHosts are the browsers' own push services. The service posts to the
// address a subscription names, so any other address is refused: otherwise a
// signed-in user could make the server call hosts of their choosing.
var pushHosts = []string{
	"fcm.googleapis.com", "android.googleapis.com", "jmt17.google.com",
	".push.services.mozilla.com", ".push.apple.com", ".notify.windows.com",
}

// CheckSubscription validates what a browser sent before it is stored.
func CheckSubscription(endpoint, p256dh, auth string) error {
	u, err := url.Parse(endpoint)
	if err != nil || len(endpoint) > 2048 || u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") {
		return ErrBadSubscription
	}
	host, known := strings.ToLower(u.Hostname()), false
	for _, h := range pushHosts {
		if host == h || (strings.HasPrefix(h, ".") && strings.HasSuffix(host, h)) {
			known = true
		}
	}
	if !known || decodedLen(p256dh) != 65 || decodedLen(auth) != 16 {
		return ErrBadSubscription
	}
	return nil
}

func decodedLen(s string) int {
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(strings.NewReplacer("+", "-", "/", "_").Replace(s), "="))
	if err != nil {
		return -1
	}
	return len(b)
}

type job struct {
	find func(context.Context) ([]store.PushSubscription, error)
	msg  Message
}

// Service sends alerts. A nil Service does nothing.
type Service struct {
	repo    *store.Repository
	http    webpush.HTTPClient
	contact string
	queue   chan job

	mu              sync.Mutex
	public, private string
}

// New returns a Service. contact is an https address the push services can
// use to identify the sender.
func New(repo *store.Repository, contact string) *Service {
	return &Service{
		repo: repo, contact: contact, queue: make(chan job, 256),
		http: &http.Client{
			Timeout:       10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// PublicKey is the key browsers subscribe with, made on first use.
func (s *Service) PublicKey(ctx context.Context) (string, error) {
	pub, _, err := s.keys(ctx)
	return pub, err
}

func (s *Service) keys(ctx context.Context) (string, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.public != "" {
		return s.public, s.private, nil
	}
	pub, priv, err := s.repo.PushKeys(ctx)
	if pub == "" && err != nil {
		return "", "", err
	}
	if pub == "" || err != nil {
		newPriv, newPub, gerr := webpush.GenerateVAPIDKeys()
		if gerr != nil {
			return "", "", gerr
		}
		if pub == "" {
			gerr = s.repo.AddPushKeys(ctx, newPub, newPriv)
		} else {
			slog.Warn("push: stored keys can't be opened, making new ones; browsers must subscribe again", "err", err)
			gerr = s.repo.ReplacePushKeys(ctx, pub, newPub, newPriv)
		}
		if gerr != nil {
			return "", "", gerr
		}
		// Whichever copy of the service stored its pair first wins.
		if pub, priv, err = s.repo.PushKeys(ctx); err != nil {
			return "", "", err
		}
		if pub == "" {
			return "", "", errors.New("push keys were not stored")
		}
	}
	s.public, s.private = pub, priv
	return pub, priv, nil
}

// ToOwner alerts a record's owner (an email).
func (s *Service) ToOwner(owner string, m Message) {
	s.enqueue(m, func(ctx context.Context) ([]store.PushSubscription, error) {
		return s.repo.PushSubscriptionsForOwner(ctx, owner)
	})
}

// ToQuoteApprovers alerts everyone who may approve a quote but the asker.
func (s *Service) ToQuoteApprovers(exceptEmail string, m Message) {
	s.enqueue(m, func(ctx context.Context) ([]store.PushSubscription, error) {
		return s.repo.PushSubscriptionsForQuoteApprovers(ctx, exceptEmail)
	})
}

// enqueue never waits: an alert must not slow down or fail the save behind it.
func (s *Service) enqueue(m Message, find func(context.Context) ([]store.PushSubscription, error)) {
	if s == nil {
		return
	}
	select {
	case s.queue <- job{find, m}:
	default:
		slog.Warn("push: queue full, alert dropped", "tag", m.Tag)
	}
}

// Run sends queued alerts, and announces due follow-ups, until ctx ends.
func (s *Service) Run(ctx context.Context) {
	for range 4 {
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case j := <-s.queue:
					jctx, cancel := context.WithTimeout(ctx, 30*time.Second)
					subs, err := j.find(jctx)
					if err == nil {
						_, err = s.Send(jctx, subs, j.msg)
					}
					cancel()
					if err != nil {
						slog.Warn("push: alert not sent", "tag", j.msg.Tag, "err", err)
					}
				}
			}
		}()
	}
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if err := s.RemindDue(ctx); err != nil {
				slog.Warn("push: due follow-ups", "err", err)
			}
		}
	}
}

// RemindDue announces follow-ups that have come due.
func (s *Service) RemindDue(ctx context.Context) error {
	due, err := s.repo.ClaimDueReminders(ctx)
	if err != nil {
		return err
	}
	for _, d := range due {
		m := Message{Title: "Follow-up due", Body: d.Title, URL: "/crm/activities", Tag: "follow-up"}
		if d.Kind == "lead" {
			m.Title, m.URL = "Lead follow-up due", "/crm?view=leads"
			if d.Ref != "" {
				m.URL += "&id=" + url.QueryEscape(d.Ref)
			}
		}
		if d.Detail != "" && !strings.EqualFold(d.Detail, d.Title) {
			m.Body += " · " + d.Detail
		}
		m.Tag += "-" + d.Kind + "-" + d.Title
		s.ToOwner(d.Owner, m)
	}
	return nil
}

// Send delivers to each browser and returns how many accepted. A browser its
// push service says is gone is forgotten.
func (s *Service) Send(ctx context.Context, subs []store.PushSubscription, m Message) (int, error) {
	if len(subs) == 0 {
		return 0, nil
	}
	pub, priv, err := s.keys(ctx)
	if err != nil {
		return 0, err
	}
	m.Title, m.Body = clip(m.Title, 120), clip(m.Body, 300)
	body, err := json.Marshal(m)
	if err != nil {
		return 0, err
	}
	sent := 0
	var last error
	for _, sub := range subs {
		resp, err := webpush.SendNotificationWithContext(ctx, body, &webpush.Subscription{
			Endpoint: sub.Endpoint, Keys: webpush.Keys{P256dh: sub.P256dh, Auth: sub.Auth},
		}, &webpush.Options{
			HTTPClient: s.http, Subscriber: s.contact, VAPIDPublicKey: pub, VAPIDPrivateKey: priv,
			TTL: 24 * 60 * 60, Urgency: webpush.UrgencyHigh,
		})
		if err != nil {
			last = err
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		switch {
		case resp.StatusCode < 300:
			sent++
		case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
			if err := s.repo.DropPushEndpoint(ctx, sub.Endpoint); err != nil {
				last = err
			}
		default:
			last = fmt.Errorf("push service answered %s", resp.Status)
		}
	}
	return sent, last
}

func clip(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n-1]) + "…"
}
