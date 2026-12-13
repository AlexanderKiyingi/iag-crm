package store

import (
	"context"
	"fmt"
	"testing"
)

// The picker cap: lookups stopped at 200 rows, so record 201 could not be
// picked at all. ?q= must reach it, and two records sharing a name must both
// come back with something that tells them apart.
func TestIntegration_LookupSearchReachesPastFirstPage(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `TRUNCATE crm_accounts CASCADE`); err != nil {
		t.Fatalf("clean: %v", err)
	}
	repo := New(pool)

	for i := 0; i < 210; i++ {
		if _, err := repo.CreateAccount(ctx, AccountInput{Name: fmt.Sprintf("Bulk %03d", i)}); err != nil {
			t.Fatalf("create bulk %d: %v", i, err)
		}
	}
	// Sorts after every "Bulk" row, so it is outside the default first page.
	for _, in := range []AccountInput{
		{Name: "Zeta Roasters", Code: "CUS-9001", Email: "a@zeta.example"},
		{Name: "Zeta Roasters", Code: "CUS-9002", Email: "b@zeta.example"},
		{Name: "Percent 50% Ltd", Email: "pct@example.com"},
	} {
		if _, err := repo.CreateAccount(ctx, in); err != nil {
			t.Fatalf("create %s: %v", in.Name, err)
		}
	}

	// Unchanged default: first 200 by name, so the Zeta rows are not there.
	page, err := repo.Lookups(ctx, "accounts", LookupOpts{})
	if err != nil {
		t.Fatalf("default: %v", err)
	}
	if len(page) != 200 {
		t.Fatalf("default page = %d rows, want 200", len(page))
	}
	for _, it := range page {
		if it.Label == "Zeta Roasters" {
			t.Fatalf("default page unexpectedly reached Zeta")
		}
	}

	// Search reaches them, case-insensitively, both duplicates kept.
	got, err := repo.Lookups(ctx, "accounts", LookupOpts{Q: "zeta"})
	if err != nil {
		t.Fatalf("q: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("q=zeta returned %d rows, want 2: %+v", len(got), got)
	}
	details := map[string]bool{got[0].Detail: true, got[1].Detail: true}
	if !details["CUS-9001"] || !details["CUS-9002"] || got[0].ID == got[1].ID {
		t.Fatalf("duplicates not told apart: %+v", got)
	}

	// Code and email are searchable too.
	if got, err = repo.Lookups(ctx, "accounts", LookupOpts{Q: "cus-9002"}); err != nil || len(got) != 1 || got[0].Detail != "CUS-9002" {
		t.Fatalf("q=code: %+v %v", got, err)
	}
	if got, err = repo.Lookups(ctx, "accounts", LookupOpts{Q: "b@zeta"}); err != nil || len(got) != 1 {
		t.Fatalf("q=email: %+v %v", got, err)
	}

	// LIKE wildcards in the query are literal.
	if got, err = repo.Lookups(ctx, "accounts", LookupOpts{Q: "50%"}); err != nil || len(got) != 1 || got[0].Label != "Percent 50% Ltd" {
		t.Fatalf("q=50%%: %+v %v", got, err)
	}
	if got, err = repo.Lookups(ctx, "accounts", LookupOpts{Q: "%"}); err != nil || len(got) != 1 {
		t.Fatalf("q=%% should match only the literal percent: %d rows %v", len(got), err)
	}

	// limit caps, and prefix matches rank first.
	if got, err = repo.Lookups(ctx, "accounts", LookupOpts{Q: "bulk", Limit: 5}); err != nil || len(got) != 5 {
		t.Fatalf("limit=5: %d rows %v", len(got), err)
	}
	if got, err = repo.Lookups(ctx, "accounts", LookupOpts{Limit: 1000}); err != nil || len(got) != MaxLookupLimit {
		t.Fatalf("limit clamp: %d rows %v", len(got), err)
	}

	// A miss is an empty list, not null.
	if got, err = repo.Lookups(ctx, "accounts", LookupOpts{Q: "no such account"}); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("miss: %#v %v", got, err)
	}

	// Contacts search their email and carry it as the detail.
	if _, err := repo.CreateContact(ctx, ContactInput{Name: "Sam Buyer", Account: "Percent 50% Ltd", Email: "sam@buyer.example"}); err != nil {
		t.Fatalf("contact: %v", err)
	}
	if got, err = repo.Lookups(ctx, "contacts", LookupOpts{Q: "SAM@BUYER"}); err != nil || len(got) != 1 || got[0].Detail != "sam@buyer.example" {
		t.Fatalf("contacts q: %+v %v", got, err)
	}

	// Every kind's SQL runs against the real schema, with and without q.
	for kind := range lookupSpecs {
		for _, opts := range []LookupOpts{{}, {Q: "x", Limit: 3}} {
			if _, err := repo.Lookups(ctx, kind, opts); err != nil {
				t.Errorf("%s %+v: %v", kind, opts, err)
			}
		}
	}
}
