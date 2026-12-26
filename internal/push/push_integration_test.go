package push

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	crmDB "github.com/iag/crm/backend/db"
	"github.com/iag/crm/backend/internal/migrate"
	"github.com/iag/crm/backend/internal/store"
)

type fakeHTTP struct {
	status map[string]int
	hits   []string
}

func (f *fakeHTTP) Do(r *http.Request) (*http.Response, error) {
	f.hits = append(f.hits, r.URL.String())
	return &http.Response{StatusCode: f.status[r.URL.String()], Status: "x", Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
}

func testSub(t *testing.T, endpoint, user, email string, approver bool) store.PushSubscription {
	t.Helper()
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return store.PushSubscription{Endpoint: endpoint, UserID: user, Email: email, ApprovesQuotes: approver,
		P256dh: base64.RawURLEncoding.EncodeToString(k.PublicKey().Bytes()), Auth: base64.RawURLEncoding.EncodeToString(make([]byte, 16))}
}

func TestIntegration_KeysSendAndReminders(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := migrate.Up(ctx, pool, crmDB.Migrations()); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `TRUNCATE crm_push_keys, crm_push_subscriptions, crm_push_reminders, crm_activities, crm_leads CASCADE`); err != nil {
		t.Fatal(err)
	}
	repo := store.New(pool, store.WithIntegrationTokenSecret("first-test-secret"))
	s := New(repo, "https://crm.example.test")
	pub, err := s.PublicKey(ctx)
	if err != nil || pub == "" {
		t.Fatalf("key %q, %v", pub, err)
	}
	if again, _ := New(repo, "x").PublicKey(ctx); again != pub {
		t.Error("a second copy of the service made its own key")
	}
	var stored string
	_ = pool.QueryRow(ctx, `SELECT private_key FROM crm_push_keys`).Scan(&stored)
	if _, priv, _ := repo.PushKeys(ctx); stored == priv || priv == "" {
		t.Error("the private key is not sealed")
	}

	live, gone := "https://fcm.googleapis.com/live", "https://fcm.googleapis.com/gone"
	for _, sub := range []store.PushSubscription{testSub(t, live, "u1", "Rep@Iag.test", false), testSub(t, gone, "u1", "rep@iag.test", false), testSub(t, "https://fcm.googleapis.com/boss", "u2", "boss@iag.test", true)} {
		if err := repo.SavePushSubscription(ctx, sub); err != nil {
			t.Fatal(err)
		}
	}
	subs, err := repo.PushSubscriptionsForOwner(ctx, "REP@iag.test")
	if err != nil || len(subs) != 2 {
		t.Fatalf("owner subscriptions %d, %v", len(subs), err)
	}
	f := &fakeHTTP{status: map[string]int{live: 201, gone: 410}}
	s.http = f
	if n, err := s.Send(ctx, subs, Message{Title: "t", Body: "b"}); n != 1 || err != nil {
		t.Fatalf("sent %d, %v", n, err)
	}
	if subs, _ = repo.PushSubscriptionsForUser(ctx, "u1"); len(subs) != 1 {
		t.Errorf("a browser that is gone was kept: %d", len(subs))
	}
	if a, _ := repo.PushSubscriptionsForQuoteApprovers(ctx, "rep@iag.test"); len(a) != 1 {
		t.Errorf("approvers %d, want 1", len(a))
	}
	if a, _ := repo.PushSubscriptionsForQuoteApprovers(ctx, "BOSS@iag.test"); len(a) != 0 {
		t.Error("the asker was told about their own request")
	}

	if _, err := pool.Exec(ctx, `INSERT INTO crm_activities (activity_type, subject, account_name, owner, due_at, status, occurred_at) VALUES
		('call','due','Acme','rep@iag.test', NOW() - INTERVAL '1 minute 1 second','planned', NOW()),
		('call','done','Acme','rep@iag.test', NOW() - INTERVAL '1 minute','done', NOW()),
		('call','later','Acme','rep@iag.test', NOW() + INTERVAL '1 hour','planned', NOW()),
		('call','old','Acme','rep@iag.test', NOW() - INTERVAL '3 days','planned', NOW()),
		('call','nobody listening','Acme','other@iag.test', NOW() - INTERVAL '2 minutes','planned', NOW())`); err != nil {
		t.Fatal(err)
	}
	due, err := repo.ClaimDueReminders(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 1 || due[0].Title != "due" {
		t.Fatalf("due = %+v", due)
	}
	if again, _ := repo.ClaimDueReminders(ctx); len(again) != 0 {
		t.Errorf("announced twice: %+v", again)
	}

	// The sealing secret changed: new keys, and browsers subscribe again.
	next := New(store.New(pool, store.WithIntegrationTokenSecret("second-test-secret")), "x")
	if p, err := next.PublicKey(ctx); err != nil || p == pub {
		t.Errorf("after a secret change: same key %v, err %v", p == pub, err)
	}
	if subs, _ = repo.PushSubscriptionsForUser(ctx, "u2"); len(subs) != 0 {
		t.Error("subscriptions to the old key were kept")
	}
}
