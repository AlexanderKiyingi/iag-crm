package handlers

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/iag/crm/backend/internal/push"
	"github.com/iag/crm/backend/internal/store"
)

// Alerts go to the new owner and to quote approvers, and never to the person
// who made the change.
func TestIntegration_AlertsOnAssignmentAndQuoteApproval(t *testing.T) {
	repo, pool := handlerTestRepo(t)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	if _, err := pool.Exec(ctx, `TRUNCATE crm_push_keys, crm_push_subscriptions, crm_quotes CASCADE`); err != nil {
		t.Fatal(err)
	}
	hits := make(chan string, 20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits <- r.URL.Path
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	for who, approver := range map[string]bool{"rep": false, "boss": true} {
		k, _ := ecdh.P256().GenerateKey(rand.Reader)
		if err := repo.SavePushSubscription(ctx, store.PushSubscription{
			Endpoint: srv.URL + "/" + who, UserID: who, Email: who + "@iag.test", ApprovesQuotes: approver,
			P256dh: base64.RawURLEncoding.EncodeToString(k.PublicKey().Bytes()), Auth: base64.RawURLEncoding.EncodeToString(make([]byte, 16)),
		}); err != nil {
			t.Fatal(err)
		}
	}
	svc := push.New(repo, "https://crm.example.test")
	go svc.Run(ctx)
	api := &API{Repo: repo, Push: svc}
	call := newTestCaller(api)
	expect := func(what, want string) {
		t.Helper()
		select {
		case got := <-hits:
			if got != want {
				t.Errorf("%s: alert went to %q, want %q", what, got, want)
			}
		case <-time.After(time.Second):
			if want != "" {
				t.Errorf("%s: no alert, want one to %s", what, want)
			}
		}
	}
	admin := []string{"md"}
	deal, err := repo.CreateDeal(ctx, store.DealInput{Name: "Roast line", Account: "Acme", Owner: "boss@iag.test"})
	if err != nil {
		t.Fatal(err)
	}
	patch := func(what, by, body, want string) {
		t.Helper()
		if code, out := call(by+"@iag.test", admin, "PATCH", "/deals/"+deal.ID, body); code != 200 {
			t.Fatalf("%s: %d %v", what, code, out)
		}
		expect(what, want)
	}
	patch("assigned to the rep", "boss", `{"owner":"rep@iag.test"}`, "/rep")
	patch("saved again, same owner", "boss", `{"owner":"rep@iag.test","name":"Roast line 2"}`, "")
	patch("no owner in the change", "boss", `{"name":"Roast line 3"}`, "")
	patch("took it themselves", "boss", `{"owner":"boss@iag.test"}`, "")

	if _, err := repo.CreateAccount(ctx, store.AccountInput{Name: "Acme"}); err != nil {
		t.Fatal(err)
	}
	q, err := repo.CreateQuote(ctx, store.QuoteInput{Account: "Acme", Total: 10, Owner: "rep@iag.test"})
	if err != nil {
		t.Fatal(err)
	}
	quote := func(what, by, status, want string) {
		t.Helper()
		if code, out := call(by+"@iag.test", admin, "PATCH", "/quotes/"+q.ID, `{"status":"`+status+`"}`); code != 200 {
			t.Fatalf("%s: %d %v", what, code, out)
		}
		expect(what, want)
	}
	quote("sent for approval", "rep", "in_review", "/boss")
	quote("sent for approval again", "rep", "in_review", "")
	quote("approved", "boss", "approved", "/rep")
}
