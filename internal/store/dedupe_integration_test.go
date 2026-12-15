package store

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// dedupeFixture is a clean database with helpers to seed rows by raw SQL, so
// the tests exercise the merge against the real schema and constraints.
type dedupeFixture struct {
	t    *testing.T
	ctx  context.Context
	pool *pgxpool.Pool
	repo *Repository
}

func newDedupeFixture(t *testing.T) *dedupeFixture {
	pool := testPool(t)
	ctx := context.Background()
	clean := func() {
		if _, err := pool.Exec(ctx, `TRUNCATE crm_accounts, crm_journeys, crm_external_refs, crm_audit_entries CASCADE`); err != nil {
			t.Fatalf("clean: %v", err)
		}
	}
	clean()
	t.Cleanup(clean)
	return &dedupeFixture{t: t, ctx: ctx, pool: pool, repo: New(pool)}
}

func (f *dedupeFixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.ctx, sql, args...); err != nil {
		f.t.Fatalf("exec %q: %v", sql, err)
	}
}

func (f *dedupeFixture) count(sql string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(f.ctx, sql, args...).Scan(&n); err != nil {
		f.t.Fatalf("count %q: %v", sql, err)
	}
	return n
}

func (f *dedupeFixture) account(name, owner, email, phone, code string) string {
	id := f.repo.NewID()
	f.exec(`INSERT INTO crm_accounts (id, name, owner, email, phone, code) VALUES ($1,$2,$3,NULLIF($4,''),NULLIF($5,''),NULLIF($6,''))`,
		id, name, owner, email, phone, code)
	return id
}

func (f *dedupeFixture) contact(accountID, name, owner, email, phone string) string {
	id := f.repo.NewID()
	f.exec(`INSERT INTO crm_contacts (id, account_id, account_name, name, owner, email, phone)
		SELECT $1, a.id, a.name, $3, $4, $5, $6 FROM crm_accounts a WHERE a.id = $2`, id, accountID, name, owner, email, phone)
	return id
}

func groupWith(groups []DuplicateGroup, id string) *DuplicateGroup {
	for i := range groups {
		for _, m := range groups[i].Members {
			if m.ID == id {
				return &groups[i]
			}
		}
	}
	return nil
}

func hasReason(g *DuplicateGroup, reason string) bool {
	for _, r := range g.Reasons {
		if r == reason {
			return true
		}
	}
	return false
}

func TestIntegration_AccountDuplicatesByEachReason(t *testing.T) {
	f := newDedupeFixture(t)
	byName1 := f.account("Acme (U) Ltd", "rep@iag.com", "", "", "")
	byName2 := f.account("ACME Limited", "rep@iag.com", "", "", "")
	byEmail1 := f.account("Kawacom", "", "sales@kawa.ug", "", "")
	byEmail2 := f.account("Kawa Commodities", "", "SALES@kawa.ug ", "", "")
	byPhone1 := f.account("Ugacof", "", "", "0772 123 456", "")
	byPhone2 := f.account("Uga Coffee Exporters", "", "", "+256772123456", "")
	alone := f.account("Nobody Like Me", "", "", "", "")
	f.exec(`INSERT INTO crm_deals (name, account_id) VALUES ('d', $1), ('d2', $1)`, byName2)

	groups, err := f.repo.FindAccountDuplicates(f.ctx, "")
	if err != nil {
		t.Fatalf("find: %v", err)
	}
	if len(groups) != 3 {
		t.Fatalf("want 3 groups, got %d: %+v", len(groups), groups)
	}
	for _, tc := range []struct{ a, b, reason string }{
		{byName1, byName2, DupReasonName}, {byEmail1, byEmail2, DupReasonEmail}, {byPhone1, byPhone2, DupReasonPhone},
	} {
		g := groupWith(groups, tc.a)
		if g == nil || groupWith(groups, tc.b) != g || len(g.Members) != 2 || !hasReason(g, tc.reason) {
			t.Errorf("%s pair not grouped: %+v", tc.reason, g)
		}
	}
	if groupWith(groups, alone) != nil {
		t.Error("a unique account was reported as a duplicate")
	}
	g := groupWith(groups, byName2)
	if g.SuggestedSurvivorID != byName2 {
		t.Errorf("survivor should be the member with deals, got %s", g.SuggestedSurvivorID)
	}
	for _, m := range g.Members {
		if m.ID == byName2 && m.References["deals"] != 2 {
			t.Errorf("reference counts wrong: %+v", m.References)
		}
	}

	// A scoped rep only sees groups inside their own book.
	scoped, err := f.repo.FindAccountDuplicates(f.ctx, "rep@iag.com")
	if err != nil || len(scoped) != 1 || groupWith(scoped, byName1) == nil {
		t.Fatalf("scoped find: %v %+v", err, scoped)
	}
}

func TestIntegration_ContactDuplicatesByEachReason(t *testing.T) {
	f := newDedupeFixture(t)
	acc := f.account("Acme", "", "", "", "")
	other := f.account("Other", "", "", "", "")
	n1 := f.contact(acc, "John Okello", "", "", "")
	n2 := f.contact(acc, "john  okello", "", "", "")
	sameNameElsewhere := f.contact(other, "John Okello", "", "", "")
	e1 := f.contact(acc, "Jane", "", "jane@acme.ug", "")
	e2 := f.contact(other, "J. Doe", "", "Jane@Acme.ug", "")
	p1 := f.contact(acc, "Peter", "", "", "0701 000 111")
	p2 := f.contact(other, "Pete", "", "", "256701000111")

	groups, err := f.repo.FindContactDuplicates(f.ctx, "")
	if err != nil {
		t.Fatalf("find: %v", err)
	}
	for _, tc := range []struct{ a, b, reason string }{
		{n1, n2, DupReasonName}, {e1, e2, DupReasonEmail}, {p1, p2, DupReasonPhone},
	} {
		g := groupWith(groups, tc.a)
		if g == nil || groupWith(groups, tc.b) != g || len(g.Members) != 2 || !hasReason(g, tc.reason) {
			t.Errorf("%s pair not grouped: %+v", tc.reason, g)
		}
	}
	if groupWith(groups, sameNameElsewhere) != nil {
		t.Error("same name at a different customer must not match on name alone")
	}
}

func TestIntegration_MergeAccountsRepointsEverything(t *testing.T) {
	f := newDedupeFixture(t)
	survivor := f.account("Acme Ltd", "", "", "", "")
	dup := f.account("ACME Limited", "", "ops@acme.ug", "0772000111", "CUS-0042")
	dup2 := f.account("Acme Co", "", "other@acme.ug", "", "")
	f.exec(`UPDATE crm_accounts SET country = 'UG', credit_limit = 5000 WHERE id = $1`, dup)
	contact := f.contact(dup, "Okello", "", "o@acme.ug", "")
	f.exec(`INSERT INTO crm_deals (name, account_id, account_name) VALUES ('deal', $1, 'ACME Limited'), ('deal2', $2, 'Acme Co')`, dup, dup2)
	f.exec(`INSERT INTO crm_quotes (ref, account_id, account_name) VALUES ('Q-1', $1, 'ACME Limited')`, dup)
	f.exec(`INSERT INTO crm_tickets (subject, account_id, account_name, contact_id) VALUES ('t', $1, 'ACME Limited', $2)`, dup, contact)
	f.exec(`INSERT INTO crm_activities (activity_type, subject, account_id, account_name) VALUES ('call', 'a', $1, 'ACME Limited')`, dup)
	f.exec(`INSERT INTO crm_leads (name, account_id, account_name) VALUES ('lead', $1, 'ACME Limited')`, dup)
	f.exec(`INSERT INTO crm_outlets (name, account_id) VALUES ('outlet', $1)`, dup)
	f.exec(`INSERT INTO crm_external_refs (source_service, source_type, source_id, target_type, target_id)
		VALUES ('crm-legacy-code', 'crm_accounts', 'ACC-0042', 'crm_accounts', $1)`, dup)

	res, err := f.repo.MergeAccounts(f.ctx, MergeInput{SurvivorID: survivor, FromIDs: []string{dup, dup2}, Actor: "tester"})
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if res.Moved["deals"] != 2 || res.Moved["quotes"] != 1 || res.Moved["tickets"] != 1 || res.Moved["activities"] != 1 ||
		res.Moved["contacts"] != 1 || res.Moved["leads"] != 1 || res.Moved["outlets"] != 1 || res.Moved["external_refs"] != 1 {
		t.Errorf("moved counts wrong: %+v", res.Moved)
	}
	for _, table := range []string{"crm_deals", "crm_quotes", "crm_tickets", "crm_activities", "crm_contacts", "crm_leads"} {
		if n := f.count(`SELECT COUNT(*)::int FROM `+table+` WHERE account_id = $1 AND account_name = 'Acme Ltd'`, survivor); n == 0 {
			t.Errorf("%s not repointed (id and name) to the survivor", table)
		}
	}
	if n := f.count(`SELECT COUNT(*)::int FROM crm_accounts WHERE id = ANY($1::uuid[])`, []string{dup, dup2}); n != 0 {
		t.Errorf("duplicates not deleted: %d remain", n)
	}
	if f.repo.ResolveLegacyID(f.ctx, "ACC-0042") != survivor {
		t.Error("legacy code still points at the deleted duplicate")
	}
	acct, err := f.repo.GetAccount(f.ctx, survivor)
	if err != nil {
		t.Fatalf("get survivor: %v", err)
	}
	if acct.Email != "ops@acme.ug" || acct.Phone != "0772000111" || acct.Country != "UG" || acct.CreditLimit != 5000 || acct.Code != "CUS-0042" {
		t.Errorf("blank survivor fields not filled from the first duplicate: %+v (filled %v)", acct, res.Filled)
	}
	// The audit line names the survivor; it never carries the uuid.
	if n := f.count(`SELECT COUNT(*)::int FROM crm_audit_entries WHERE action = 'AccountsMerged' AND detail LIKE '%' || $1 || '%' AND detail NOT LIKE '%' || $2 || '%' AND user_name = 'tester'`, acct.Name, survivor); n != 1 {
		t.Error("no audit entry for the merge naming the survivor")
	}
}

func TestIntegration_MergeAccountsKeepsSurvivorValues(t *testing.T) {
	f := newDedupeFixture(t)
	survivor := f.account("Acme", "", "keep@acme.ug", "", "CUS-0001")
	dup := f.account("Acme Ltd", "", "drop@acme.ug", "", "CUS-0002")
	if _, err := f.repo.MergeAccounts(f.ctx, MergeInput{SurvivorID: survivor, FromIDs: []string{dup}}); err != nil {
		t.Fatalf("merge: %v", err)
	}
	acct, _ := f.repo.GetAccount(f.ctx, survivor)
	if acct.Email != "keep@acme.ug" || acct.Code != "CUS-0001" {
		t.Errorf("survivor's own values overwritten: %+v", acct)
	}
}

func TestIntegration_MergeAccountsRollsBackOnFailure(t *testing.T) {
	f := newDedupeFixture(t)
	survivor := f.account("Acme", "", "", "", "")
	dup := f.account("Acme Ltd", "", "x@acme.ug", "", "")
	f.exec(`INSERT INTO crm_deals (name, account_id, account_name) VALUES ('deal', $1, 'Acme Ltd')`, dup)
	contact := f.contact(dup, "Okello", "", "", "")
	// Fail at the delete step, after every repoint and fill has run.
	f.exec(`CREATE OR REPLACE FUNCTION crm_test_block_delete() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'blocked by test'; END $$`)
	f.exec(`CREATE TRIGGER crm_test_block_delete BEFORE DELETE ON crm_accounts FOR EACH ROW EXECUTE FUNCTION crm_test_block_delete()`)
	t.Cleanup(func() {
		_, _ = f.pool.Exec(f.ctx, `DROP TRIGGER IF EXISTS crm_test_block_delete ON crm_accounts`)
		_, _ = f.pool.Exec(f.ctx, `DROP FUNCTION IF EXISTS crm_test_block_delete()`)
	})

	_, err := f.repo.MergeAccounts(f.ctx, MergeInput{SurvivorID: survivor, FromIDs: []string{dup}})
	if err == nil || !strings.Contains(err.Error(), "blocked by test") {
		t.Fatalf("want the injected failure, got %v", err)
	}
	if n := f.count(`SELECT COUNT(*)::int FROM crm_deals WHERE account_id = $1`, dup); n != 1 {
		t.Error("deal repoint was not rolled back")
	}
	if n := f.count(`SELECT COUNT(*)::int FROM crm_contacts WHERE id = $1 AND account_id = $2`, contact, dup); n != 1 {
		t.Error("contact repoint was not rolled back")
	}
	if n := f.count(`SELECT COUNT(*)::int FROM crm_accounts WHERE id = $1 AND email IS NULL`, survivor); n != 1 {
		t.Error("survivor field fill was not rolled back")
	}
	if n := f.count(`SELECT COUNT(*)::int FROM crm_audit_entries WHERE action = 'AccountsMerged'`); n != 0 {
		t.Error("audit entry written for a failed merge")
	}
}

func TestIntegration_MergeRefusesSelfUnknownAndOutOfScope(t *testing.T) {
	f := newDedupeFixture(t)
	mine := f.account("Acme", "rep@iag.com", "", "", "")
	mine2 := f.account("Acme Ltd", "rep@iag.com", "", "", "")
	theirs := f.account("Acme Co", "other@iag.com", "", "", "")

	if _, err := f.repo.MergeAccounts(f.ctx, MergeInput{SurvivorID: mine, FromIDs: []string{mine}}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("self-merge: want ErrInvalidInput, got %v", err)
	}
	if _, err := f.repo.MergeAccounts(f.ctx, MergeInput{SurvivorID: mine, FromIDs: []string{f.repo.NewID()}}); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown duplicate: want ErrNotFound, got %v", err)
	}
	if _, err := f.repo.MergeAccounts(f.ctx, MergeInput{SurvivorID: f.repo.NewID(), FromIDs: []string{mine}}); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown survivor: want ErrNotFound, got %v", err)
	}
	if _, err := f.repo.MergeAccounts(f.ctx, MergeInput{SurvivorID: mine, FromIDs: []string{theirs}, ScopeOwner: "rep@iag.com"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("another rep's account: want ErrNotFound, got %v", err)
	}
	if n := f.count(`SELECT COUNT(*)::int FROM crm_accounts`); n != 3 {
		t.Fatalf("a refused merge deleted something: %d accounts left", n)
	}
	if _, err := f.repo.MergeAccounts(f.ctx, MergeInput{SurvivorID: mine, FromIDs: []string{mine2}, ScopeOwner: "rep@iag.com"}); err != nil {
		t.Errorf("rep merging their own accounts: %v", err)
	}
}

func TestIntegration_MergeContactsRepointsEverything(t *testing.T) {
	f := newDedupeFixture(t)
	acc := f.account("Acme", "", "", "", "")
	survivor := f.contact(acc, "John Okello", "", "", "")
	dup := f.contact(acc, "john okello", "", "john@acme.ug", "0772000222")
	f.exec(`UPDATE crm_contacts SET attrs = '{"notes":"from dup","x":"dup"}', is_primary = TRUE WHERE id = $1`, dup)
	f.exec(`UPDATE crm_contacts SET attrs = '{"x":"survivor"}' WHERE id = $1`, survivor)
	f.exec(`INSERT INTO crm_activities (activity_type, subject, account_id, contact_id) VALUES ('call', 'a', $1, $2)`, acc, dup)
	f.exec(`INSERT INTO crm_tickets (subject, account_id, account_name, contact_id) VALUES ('t', $1, 'Acme', $2)`, acc, dup)
	var journey string
	if err := f.pool.QueryRow(f.ctx, `INSERT INTO crm_journeys (name) VALUES ('welcome') RETURNING id::text`).Scan(&journey); err != nil {
		t.Fatalf("journey: %v", err)
	}
	f.exec(`INSERT INTO crm_journey_enrollments (journey_id, contact_id, enrolled_at) VALUES ($1, $2, NOW() - interval '1 day'), ($1, $3, NOW())`, journey, survivor, dup)

	res, err := f.repo.MergeContacts(f.ctx, MergeInput{SurvivorID: survivor, FromIDs: []string{dup}})
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if res.Moved["activities"] != 1 || res.Moved["tickets"] != 1 || res.Moved["journey_enrollments"] != 1 {
		t.Errorf("moved counts wrong: %+v", res.Moved)
	}
	for _, table := range []string{"crm_activities", "crm_tickets"} {
		if n := f.count(`SELECT COUNT(*)::int FROM `+table+` WHERE contact_id = $1`, survivor); n != 1 {
			t.Errorf("%s not repointed", table)
		}
	}
	if n := f.count(`SELECT COUNT(*)::int FROM crm_journey_enrollments WHERE contact_id = $1 AND status = 'active'`, survivor); n != 1 {
		t.Errorf("want exactly one active enrolment per journey after merge, got %d", n)
	}
	if n := f.count(`SELECT COUNT(*)::int FROM crm_contacts WHERE id = $1`, dup); n != 0 {
		t.Error("duplicate contact not deleted")
	}
	c, err := f.repo.GetContact(f.ctx, survivor)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if c.Email != "john@acme.ug" || c.Phone != "0772000222" || !c.Primary || c.Attrs["notes"] != "from dup" || c.Attrs["x"] != "survivor" {
		t.Errorf("survivor not filled correctly: %+v", c)
	}
	if _, err := f.repo.MergeContacts(f.ctx, MergeInput{SurvivorID: survivor, FromIDs: []string{survivor}}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("contact self-merge: want ErrInvalidInput, got %v", err)
	}
	if n := f.count(`SELECT COUNT(*)::int FROM crm_audit_entries WHERE action = 'ContactsMerged'`); n != 1 {
		t.Error("no audit entry for the contact merge")
	}
}
