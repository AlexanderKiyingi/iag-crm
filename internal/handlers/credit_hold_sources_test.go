package handlers

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	crmDB "github.com/iag/crm/backend/db"
	"github.com/iag/crm/backend/internal/migrate"
	"github.com/iag/crm/backend/internal/store"
)

// srcEvent builds one Finance hold/release event the way the new Finance sends
// it: a source, one counter across sources, and the overall standing after it.
// A nil source/onHold builds the older shape that carried neither.
func srcEvent(typ string, episode int, code, source string, onHold *bool) (string, map[string]any) {
	data := map[string]any{"customerCode": code, "customerName": "Kampala Premium Beverages", "entityId": "ent-1", "reason": "Invoices 60 days overdue"}
	if typ == store.CreditHoldType {
		data["heldBy"], data["heldAt"] = "Finance", "2026-12-22T08:00:00Z"
	} else {
		data["releasedBy"], data["releasedAt"] = "Finance", "2026-12-22T09:00:00Z"
	}
	if source != "" {
		data["source"] = source
	}
	if onHold != nil {
		data["onHold"] = *onHold
	}
	return fmt.Sprintf("%s:ent-1:%s:%d", typ, code, episode), data
}

func bp(b bool) *bool { return &b }

func TestCreditHoldMessagesNameTheSource(t *testing.T) {
	h := store.CreditHold{CustomerCode: "CUS-1", CustomerName: "Kampala Premium Beverages", OnHold: true,
		Sources: []string{store.CreditSourceDunning}, Reason: "Invoices 60 days overdue"}
	if got := h.Message(); got != "Kampala Premium Beverages is on credit hold with Finance: Invoices 60 days overdue. Ask Finance to release it." {
		t.Fatalf("dunning: %q", got)
	}
	h.Sources = []string{store.CreditSourceCreditLimit}
	if got := h.Message(); got != "Kampala Premium Beverages is over its credit limit; ask Finance for a credit override for this order." {
		t.Fatalf("credit_limit: %q", got)
	}
	if got := h.WarningMessage(); !strings.Contains(got, "over its credit limit") || !strings.Contains(got, "credit override") {
		t.Fatalf("credit_limit warning: %q", got)
	}
	h.Sources = []string{store.CreditSourceCreditLimit, store.CreditSourceDunning}
	if got := h.Message(); !strings.Contains(got, "credit hold with Finance") || !strings.Contains(got, "over its credit limit") || !strings.Contains(got, "credit override") {
		t.Fatalf("both: %q", got)
	}
	if got := h.WarningMessage(); !strings.Contains(got, "credit hold with Finance") || !strings.Contains(got, "over its credit limit") {
		t.Fatalf("both warning: %q", got)
	}
}

// Credit-limit and dunning holds are kept apart: neither lifts the other, an
// event is applied only for a higher episode than the customer's last, and
// `onHold` settles any disagreement.
func TestIntegration_CreditHoldSources(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migrate.Up(ctx, pool, crmDB.Migrations()); err != nil {
		t.Fatal(err)
	}
	repo := store.New(pool)
	tag := strings.ReplaceAll(time.Now().Format("150405.000000000"), ".", "")
	var codes []string
	t.Cleanup(func() {
		defer pool.Close()
		for _, c := range codes {
			_, _ = pool.Exec(context.Background(), `DELETE FROM crm_finance_credit_holds WHERE customer_code = $1`, c)
		}
	})
	fresh := func(n string) string { c := "CUS-S" + n + tag; codes = append(codes, c); return c }
	apply := func(typ string, ep int, code, source string, onHold *bool) bool {
		t.Helper()
		id, data := srcEvent(typ, ep, code, source, onHold)
		changed, err := repo.ApplyFinanceCreditEvent(ctx, id, typ, data)
		if err != nil {
			t.Fatal(err)
		}
		return changed
	}
	state := func(code string) store.CreditHold {
		t.Helper()
		h, err := repo.CreditHoldFor(ctx, code)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	want := func(code string, onHold bool, sources ...string) {
		t.Helper()
		h := state(code)
		if h.OnHold != onHold || strings.Join(h.Sources, ",") != strings.Join(sources, ",") {
			t.Fatalf("%s: onHold=%v sources=%v, want %v %v", code, h.OnHold, h.Sources, onHold, sources)
		}
	}
	const dun, lim = store.CreditSourceDunning, store.CreditSourceCreditLimit
	H, R := store.CreditHoldType, store.CreditReleasedType

	// In order: each source's release lifts only itself.
	a := fresh("A")
	apply(H, 1, a, dun, bp(true))
	want(a, true, dun)
	apply(H, 2, a, lim, bp(true))
	want(a, true, lim, dun)
	if got := state(a).Message(); !strings.Contains(got, "credit hold with Finance") || !strings.Contains(got, "over its credit limit") {
		t.Fatalf("both sources not named: %q", got)
	}
	apply(R, 3, a, lim, bp(true))
	want(a, true, dun)
	apply(R, 4, a, dun, bp(false))
	want(a, false)
	// The other way round: the dunning release leaves the limit hold standing.
	b := fresh("B")
	apply(H, 1, b, lim, bp(true))
	apply(H, 2, b, dun, bp(true))
	apply(R, 3, b, dun, bp(true))
	want(b, true, lim)
	apply(R, 4, b, lim, bp(false))
	want(b, false)

	// Out of order: delivery 1,2,4,3 — the clear at 4 stands; the late 3 is ignored.
	c := fresh("C")
	apply(H, 1, c, lim, bp(true))
	apply(H, 2, c, dun, bp(true))
	apply(R, 4, c, dun, bp(false))
	want(c, false)
	if apply(R, 3, c, lim, bp(true)) {
		t.Fatal("a late event with a lower episode was applied")
	}
	want(c, false)
	// 1,4,2,3: everything after the clear at 4 is stale, a hold included.
	d := fresh("D")
	apply(H, 1, d, lim, bp(true))
	apply(R, 4, d, lim, bp(false))
	if apply(H, 2, d, dun, bp(true)) || apply(H, 3, d, lim, bp(true)) {
		t.Fatal("stale hold was applied after a later release")
	}
	want(d, false)
	// A repeat of the same event changes nothing.
	if apply(R, 4, d, lim, bp(false)) {
		t.Fatal("repeat applied")
	}
	// A hold then its late older release: still held.
	e := fresh("E")
	apply(H, 5, e, lim, bp(true))
	if apply(R, 4, e, lim, bp(false)) {
		t.Fatal("older release applied")
	}
	want(e, true, lim)

	// onHold wins over the rows. A source release while Finance says the
	// customer is still held, with no hold row for the other source: held.
	f := fresh("F")
	apply(R, 2, f, lim, bp(true))
	want(f, true, dun)
	// A hold that Finance says leaves the customer clear: clear.
	apply(R, 3, f, dun, bp(false))
	want(f, false)
	g := fresh("G")
	apply(H, 1, g, dun, bp(true))
	apply(H, 2, g, lim, bp(false))
	want(g, false)

	// Events from before `source`/`onHold`: dunning, and the old release that
	// carries its hold's own episode still lifts it.
	o := fresh("O")
	apply(H, 1, o, "", nil)
	want(o, true, dun)
	apply(R, 1, o, "", nil)
	want(o, false)

	// Rows stay one per (customer, source).
	var n int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM crm_finance_credit_holds WHERE customer_code = $1`, a).Scan(&n); err != nil || n != 2 {
		t.Fatalf("rows for A: %d %v", n, err)
	}
}
