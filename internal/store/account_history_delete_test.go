package store

import (
	"context"
	"errors"
	"testing"
)

// A customer that has traded — deals, outlets, or a link to a distribution
// outlet — is never deleted: those links are ON DELETE SET NULL or live in
// DMS, so a delete would orphan them. The refusal says to set it inactive.
func TestIntegration_DeleteAccountRefusesTradingHistory(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	repo := New(pool)

	withDeal, err := repo.CreateAccount(ctx, AccountInput{Name: uniq("Deal History Ltd")})
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	if _, err := repo.CreateDeal(ctx, DealInput{Name: uniq("Deal"), AccountID: withDeal.ID, Amount: 10}); err != nil {
		t.Fatalf("create deal: %v", err)
	}
	err = repo.DeleteAccount(ctx, withDeal.ID)
	var ref *ReferencedError
	if !errors.As(err, &ref) || !errors.Is(err, ErrConflict) {
		t.Fatalf("delete account with a deal: got %v, want *ReferencedError", err)
	}
	if want := "This customer has 1 deal; set its status to inactive instead of deleting it"; ref.Message != want {
		t.Fatalf("message = %q, want %q", ref.Message, want)
	}
	if _, err := repo.GetAccount(ctx, withDeal.ID); err != nil {
		t.Fatalf("refused delete removed the account: %v", err)
	}

	linked, err := repo.CreateAccount(ctx, AccountInput{Name: uniq("DMS Linked Ltd"), DmsRef: "OUT-" + uniq("x")})
	if err != nil {
		t.Fatalf("create linked account: %v", err)
	}
	err = repo.DeleteAccount(ctx, linked.ID)
	if !errors.As(err, &ref) {
		t.Fatalf("delete DMS-linked account: got %v, want *ReferencedError", err)
	}
	if want := "This customer is linked to a distribution outlet; set its status to inactive instead of deleting it"; ref.Message != want {
		t.Fatalf("message = %q, want %q", ref.Message, want)
	}

	plain, err := repo.CreateAccount(ctx, AccountInput{Name: uniq("Created By Mistake Ltd")})
	if err != nil {
		t.Fatalf("create plain account: %v", err)
	}
	if err := repo.DeleteAccount(ctx, plain.ID); err != nil {
		t.Fatalf("delete unused account: %v", err)
	}
}

func TestAccountReferencedErrorHistoryWording(t *testing.T) {
	for _, c := range []struct {
		refs accountRefs
		want string
	}{
		{accountRefs{Deals: 2}, "This customer has 2 deals; set its status to inactive instead of deleting it"},
		{accountRefs{Contacts: 1, Outlets: 1, DMSLinked: true}, "This customer has 1 contact and 1 outlet and is linked to a distribution outlet; set its status to inactive instead of deleting it"},
		{accountRefs{Quotes: 1}, "This customer still has 1 quote; move or delete them first"},
	} {
		if got := accountReferencedError(c.refs).Message; got != c.want {
			t.Errorf("%+v: got %q, want %q", c.refs, got, c.want)
		}
	}
}
