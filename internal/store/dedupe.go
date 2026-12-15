package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
)

// Duplicate detection and merging for customers (crm_accounts) and contacts.
//
// Detection is deliberately conservative and explainable: two records are
// candidates when they share a normalised name, an email address, or a phone
// number, and every group says which of those matched. Nothing is merged
// automatically — a person picks the survivor and confirms.
//
// A merge runs in one transaction: every reference to a duplicate is repointed
// at the survivor (ids and the denormalised account_name columns), blank
// survivor fields are filled from the duplicates, the duplicates are deleted
// and an audit entry is written. Any failure rolls the whole thing back.

// Duplicate match reasons, as returned in DuplicateGroup.Reasons.
const (
	DupReasonName  = "name"
	DupReasonEmail = "email"
	DupReasonPhone = "phone"
)

// legalSuffixes are the company-form words dropped from the END of a customer
// name before comparison, so "Acme (U) Ltd" and "ACME Limited" match. Only
// trailing tokens are stripped: "Co" in "Co-operative Union" is part of the name.
var legalSuffixes = map[string]bool{
	"ltd": true, "limited": true, "co": true, "company": true, "inc": true,
	"incorporated": true, "llc": true, "plc": true, "corp": true,
	"corporation": true, "gmbh": true, "sa": true, "smc": true, "u": true,
	"pty": true, "bv": true, "ag": true, "lp": true, "llp": true,
}

// nameTokens lowercases, maps "&" to "and", turns every non letter/digit into a
// separator and returns the remaining words.
func nameTokens(s string) []string {
	s = strings.ToLower(strings.ReplaceAll(s, "&", " and "))
	return strings.FieldsFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

// NormalizeCompanyName is the comparison key for a customer name: lowercase,
// punctuation removed, whitespace collapsed, a leading "the" and trailing legal
// suffixes (ltd, limited, co, inc, (u), …) dropped. A name made only of
// suffix words keeps them rather than collapsing to "".
func NormalizeCompanyName(s string) string {
	tokens := nameTokens(s)
	if len(tokens) == 0 {
		return ""
	}
	core := tokens
	if len(core) > 1 && core[0] == "the" {
		core = core[1:]
	}
	for len(core) > 1 && legalSuffixes[core[len(core)-1]] {
		core = core[:len(core)-1]
	}
	if len(core) == 1 && legalSuffixes[core[0]] && len(tokens) > 1 {
		core = tokens
	}
	return strings.Join(core, " ")
}

// NormalizePersonName is the comparison key for a contact name: lowercase,
// punctuation removed, whitespace collapsed. No suffix stripping.
func NormalizePersonName(s string) string {
	return strings.Join(nameTokens(s), " ")
}

// NormalizeEmail lowercases and trims; anything without an "@" is not an
// address and yields "".
func NormalizeEmail(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if !strings.Contains(s, "@") || strings.HasPrefix(s, "@") || strings.HasSuffix(s, "@") {
		return ""
	}
	return s
}

// NormalizePhone keeps digits only and compares on the trailing nine, so a
// local "0772 123 456" and an international "+256 772 123456" match. Fewer
// than seven digits is not a usable number and yields "".
func NormalizePhone(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	d := b.String()
	if len(d) < 7 {
		return ""
	}
	if len(d) > 9 {
		d = d[len(d)-9:]
	}
	return d
}

// DuplicateMember is one record in a candidate group. References counts the
// rows that would move to the survivor if this record were merged away.
type DuplicateMember struct {
	ID         string         `json:"id"`
	Code       string         `json:"code,omitempty"`
	Name       string         `json:"name"`
	Email      string         `json:"email,omitempty"`
	Phone      string         `json:"phone,omitempty"`
	Owner      string         `json:"owner,omitempty"`
	AccountID  string         `json:"account_id,omitempty"`
	Account    string         `json:"account,omitempty"`
	Status     string         `json:"status,omitempty"`
	CreatedAt  time.Time      `json:"created_at"`
	UpdatedAt  time.Time      `json:"updated_at"`
	References map[string]int `json:"references"`
}

// DuplicateGroup is a set of records that look like the same customer or
// contact. Reasons lists every rule that linked members of the group (name,
// email, phone); groups are transitive, so A~B by email and B~C by phone is
// one group of three with reasons [email, phone].
type DuplicateGroup struct {
	Key                 string            `json:"key"`
	Reasons             []string          `json:"reasons"`
	Members             []DuplicateMember `json:"members"`
	SuggestedSurvivorID string            `json:"suggested_survivor_id"`
}

// dupCandidate is the input to groupDuplicates: one record and its match keys.
type dupCandidate struct {
	member DuplicateMember
	keys   map[string]string // reason -> normalised key ("" = no key)
}

// groupDuplicates links candidates that share any non-empty key (union-find)
// and returns groups of two or more, largest first. Pure; unit tested.
func groupDuplicates(cands []dupCandidate) []DuplicateGroup {
	parent := make([]int, len(cands))
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(i int) int {
		for parent[i] != i {
			parent[i] = parent[parent[i]]
			i = parent[i]
		}
		return i
	}
	// reasonsByRoot is filled after unions; record each linking pair's reason.
	type link struct {
		a, b   int
		reason string
	}
	var links []link
	for _, reason := range []string{DupReasonName, DupReasonEmail, DupReasonPhone} {
		first := map[string]int{}
		for i, c := range cands {
			k := c.keys[reason]
			if k == "" {
				continue
			}
			if j, ok := first[k]; ok {
				links = append(links, link{j, i, reason})
				ra, rb := find(j), find(i)
				if ra != rb {
					parent[rb] = ra
				}
				continue
			}
			first[k] = i
		}
	}
	members := map[int][]int{}
	for i := range cands {
		r := find(i)
		members[r] = append(members[r], i)
	}
	reasons := map[int]map[string]bool{}
	for _, l := range links {
		r := find(l.a)
		if reasons[r] == nil {
			reasons[r] = map[string]bool{}
		}
		reasons[r][l.reason] = true
	}
	var out []DuplicateGroup
	for root, idx := range members {
		if len(idx) < 2 {
			continue
		}
		g := DuplicateGroup{}
		for _, reason := range []string{DupReasonName, DupReasonEmail, DupReasonPhone} {
			if reasons[root][reason] {
				g.Reasons = append(g.Reasons, reason)
			}
		}
		for _, i := range idx {
			g.Members = append(g.Members, cands[i].member)
		}
		// Oldest first: the earliest record is usually the one other systems
		// already point at.
		sort.SliceStable(g.Members, func(a, b int) bool {
			if !g.Members[a].CreatedAt.Equal(g.Members[b].CreatedAt) {
				return g.Members[a].CreatedAt.Before(g.Members[b].CreatedAt)
			}
			return g.Members[a].ID < g.Members[b].ID
		})
		g.Key = g.Members[0].ID
		g.SuggestedSurvivorID = suggestSurvivor(g.Members)
		out = append(out, g)
	}
	sort.SliceStable(out, func(a, b int) bool {
		if len(out[a].Members) != len(out[b].Members) {
			return len(out[a].Members) > len(out[b].Members)
		}
		return out[a].Key < out[b].Key
	})
	return out
}

// suggestSurvivor picks the member with the most references; ties go to the
// oldest (members arrive oldest first).
func suggestSurvivor(members []DuplicateMember) string {
	best, bestRefs := "", -1
	for _, m := range members {
		n := 0
		for _, v := range m.References {
			n += v
		}
		if n > bestRefs {
			best, bestRefs = m.ID, n
		}
	}
	return best
}

// accountRefTables are every table that points at crm_accounts.id, with
// whether it also carries the denormalised account_name display column.
// Keep in step with the migrations: a table missing here would block the
// delete (RESTRICT) or silently lose its link (SET NULL).
var accountRefTables = []struct {
	table   string
	hasName bool
}{
	{"crm_contacts", true},
	{"crm_deals", true},
	{"crm_quotes", true},
	{"crm_tickets", true},
	{"crm_activities", true},
	{"crm_leads", true},
	{"crm_buying_signals", true},
	{"crm_outlets", false},
	{"crm_loyalty_outlets", false},
}

// contactRefTables are every table that points at crm_contacts.id.
var contactRefTables = []string{"crm_activities", "crm_tickets", "crm_journey_enrollments"}

// refKey turns "crm_deals" into "deals" for the API.
func refKey(table string) string { return strings.TrimPrefix(table, "crm_") }

// countRefs counts rows per id in each table, keyed by refKey(table).
func (r *Repository) countRefs(ctx context.Context, col string, tables []string, ids []string) (map[string]map[string]int, error) {
	out := map[string]map[string]int{}
	for _, id := range ids {
		out[id] = map[string]int{}
		for _, t := range tables {
			out[id][refKey(t)] = 0
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	for _, t := range tables {
		rows, err := r.db(ctx).Query(ctx,
			`SELECT `+col+`::text, COUNT(*)::int FROM `+t+` WHERE `+col+` = ANY($1::uuid[]) GROUP BY `+col, ids)
		if err != nil {
			return nil, fmt.Errorf("count %s refs: %w", t, err)
		}
		for rows.Next() {
			var id string
			var n int
			if err := rows.Scan(&id, &n); err != nil {
				rows.Close()
				return nil, err
			}
			if out[id] != nil {
				out[id][refKey(t)] = n
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func accountRefTableNames() []string {
	out := make([]string, 0, len(accountRefTables))
	for _, t := range accountRefTables {
		out = append(out, t.table)
	}
	return out
}

// FindAccountDuplicates returns candidate customer groups. scopeOwner confines
// a sales rep to their own book, exactly as ListAccounts does.
func (r *Repository) FindAccountDuplicates(ctx context.Context, scopeOwner string) ([]DuplicateGroup, error) {
	where, args := "", []any{}
	if scopeOwner != "" {
		where, args = " WHERE owner = $1", append(args, scopeOwner)
	}
	rows, err := r.db(ctx).Query(ctx, `
		SELECT id::text, COALESCE(code, ''), name, COALESCE(email, ''), COALESCE(phone, ''), owner, status, created_at, updated_at
		FROM crm_accounts`+where, args...)
	if err != nil {
		return nil, err
	}
	var cands []dupCandidate
	for rows.Next() {
		var m DuplicateMember
		if err := rows.Scan(&m.ID, &m.Code, &m.Name, &m.Email, &m.Phone, &m.Owner, &m.Status, &m.CreatedAt, &m.UpdatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		cands = append(cands, dupCandidate{member: m, keys: map[string]string{
			DupReasonName:  NormalizeCompanyName(m.Name),
			DupReasonEmail: NormalizeEmail(m.Email),
			DupReasonPhone: NormalizePhone(m.Phone),
		}})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return r.finishGroups(ctx, groupDuplicates(cands), "account_id", accountRefTableNames())
}

// FindContactDuplicates returns candidate contact groups. A shared name only
// counts within the same customer — two "John Okello"s at different companies
// are usually two people — while a shared email or phone counts anywhere.
func (r *Repository) FindContactDuplicates(ctx context.Context, scopeOwner string) ([]DuplicateGroup, error) {
	where, args := "", []any{}
	if scopeOwner != "" {
		where, args = " WHERE owner = $1", append(args, scopeOwner)
	}
	rows, err := r.db(ctx).Query(ctx, `
		SELECT id::text, account_id::text, account_name, name, email, phone, owner, status, created_at, updated_at
		FROM crm_contacts`+where, args...)
	if err != nil {
		return nil, err
	}
	var cands []dupCandidate
	for rows.Next() {
		var m DuplicateMember
		if err := rows.Scan(&m.ID, &m.AccountID, &m.Account, &m.Name, &m.Email, &m.Phone, &m.Owner, &m.Status, &m.CreatedAt, &m.UpdatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		nameKey := ""
		if n := NormalizePersonName(m.Name); n != "" {
			nameKey = m.AccountID + "|" + n
		}
		cands = append(cands, dupCandidate{member: m, keys: map[string]string{
			DupReasonName:  nameKey,
			DupReasonEmail: NormalizeEmail(m.Email),
			DupReasonPhone: NormalizePhone(m.Phone),
		}})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return r.finishGroups(ctx, groupDuplicates(cands), "contact_id", contactRefTables)
}

// finishGroups attaches reference counts and re-picks the suggested survivor
// now that counts are known.
func (r *Repository) finishGroups(ctx context.Context, groups []DuplicateGroup, col string, tables []string) ([]DuplicateGroup, error) {
	var ids []string
	for _, g := range groups {
		for _, m := range g.Members {
			ids = append(ids, m.ID)
		}
	}
	counts, err := r.countRefs(ctx, col, tables, ids)
	if err != nil {
		return nil, err
	}
	for gi := range groups {
		for mi := range groups[gi].Members {
			groups[gi].Members[mi].References = counts[groups[gi].Members[mi].ID]
		}
		groups[gi].SuggestedSurvivorID = suggestSurvivor(groups[gi].Members)
	}
	if groups == nil {
		groups = []DuplicateGroup{}
	}
	return groups, nil
}

// MergeInput names the survivor and the records folded into it. ScopeOwner,
// when set, confines the caller to records they own (or that have no owner).
type MergeInput struct {
	SurvivorID string
	FromIDs    []string
	ScopeOwner string
	Actor      string
}

// MergeResult reports what a merge did.
type MergeResult struct {
	SurvivorID string         `json:"survivor_id"`
	MergedIDs  []string       `json:"merged_ids"`
	Moved      map[string]int `json:"moved"`
	Filled     []string       `json:"filled"`
}

// validateMerge checks ids before any SQL runs.
// Ids are lowercased so they compare equal to Postgres's uuid::text output.
func validateMerge(in MergeInput) (string, []string, error) {
	survivor := strings.ToLower(strings.TrimSpace(in.SurvivorID))
	if !uuidShape.MatchString(survivor) {
		return "", nil, fmt.Errorf("%w: %s", ErrNotFound, survivor)
	}
	seen := map[string]bool{}
	var from []string
	for _, id := range in.FromIDs {
		id = strings.ToLower(strings.TrimSpace(id))
		if id == "" || seen[id] {
			continue
		}
		if id == survivor {
			return "", nil, fmt.Errorf("%w: cannot merge a record into itself", ErrInvalidInput)
		}
		if !uuidShape.MatchString(id) {
			return "", nil, fmt.Errorf("%w: %q is not a record id", ErrInvalidInput, id)
		}
		seen[id] = true
		from = append(from, id)
	}
	if len(from) == 0 {
		return "", nil, fmt.Errorf("%w: from_ids must name at least one other record", ErrInvalidInput)
	}
	if len(from) > MaxMergeIDs {
		return "", nil, fmt.Errorf("%w: at most %d records per merge", ErrInvalidInput, MaxMergeIDs)
	}
	return survivor, from, nil
}

// MaxMergeIDs caps from_ids so one request cannot hold row locks on an
// unbounded set.
const MaxMergeIDs = 50

// lockForMerge locks the survivor and the duplicates and checks they exist and
// are within the caller's scope. A record outside scope is reported exactly as
// a missing one, so existence does not leak.
func (r *Repository) lockForMerge(ctx context.Context, table string, survivor string, from []string, scopeOwner string) (map[string]string, error) {
	all := append([]string{survivor}, from...)
	rows, err := r.db(ctx).Query(ctx,
		`SELECT id::text, name, owner FROM `+table+` WHERE id = ANY($1::uuid[]) ORDER BY id FOR UPDATE`, all)
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	for rows.Next() {
		var id, name, owner string
		if err := rows.Scan(&id, &name, &owner); err != nil {
			rows.Close()
			return nil, err
		}
		if scopeOwner != "" && owner != "" && owner != scopeOwner {
			continue
		}
		names[id] = name
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, id := range all {
		if _, ok := names[id]; !ok {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
		}
	}
	return names, nil
}

// fillColumn copies the first non-blank value among the duplicates (in from_ids
// order) into the survivor's column when the survivor's is blank. blank is a
// SQL predicate template over "%s" (the qualified column).
func (r *Repository) fillColumn(ctx context.Context, table, col, blank, survivor string, from []string) (bool, error) {
	s := fmt.Sprintf(blank, "s."+col)
	d := fmt.Sprintf(blank, "d."+col)
	q := fmt.Sprintf(`
		UPDATE %[1]s s SET %[2]s = (
			SELECT d.%[2]s FROM %[1]s d
			JOIN unnest($2::uuid[]) WITH ORDINALITY AS u(id, ord) ON d.id = u.id
			WHERE NOT (%[4]s) ORDER BY u.ord LIMIT 1
		), updated_at = NOW()
		WHERE s.id = $1 AND (%[3]s) AND EXISTS (
			SELECT 1 FROM %[1]s d WHERE d.id = ANY($2::uuid[]) AND NOT (%[4]s)
		)`, table, col, s, d)
	tag, err := r.db(ctx).Exec(ctx, q, survivor, from)
	if err != nil {
		return false, fmt.Errorf("fill %s.%s: %w", table, col, err)
	}
	return tag.RowsAffected() > 0, nil
}

const (
	blankText = "COALESCE(btrim(%s), '') = ''"
	blankNull = "%s IS NULL"
	blankZero = "COALESCE(%s, 0) = 0"
)

// repointExternalRefs moves crm_external_refs correlation rows (legacy codes,
// imports) from the duplicates to the survivor so old references still resolve.
func (r *Repository) repointExternalRefs(ctx context.Context, survivor string, from []string) (int, error) {
	tag, err := r.db(ctx).Exec(ctx,
		`UPDATE crm_external_refs SET target_id = $1 WHERE target_id = ANY($2::text[])`, survivor, from)
	if err != nil {
		return 0, fmt.Errorf("repoint external refs: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// MergeAccounts folds the from-accounts into the survivor. See the file
// comment for the steps; all of them commit together or not at all.
func (r *Repository) MergeAccounts(ctx context.Context, in MergeInput) (MergeResult, error) {
	survivor, from, err := validateMerge(in)
	if err != nil {
		return MergeResult{}, err
	}
	res := MergeResult{SurvivorID: survivor, MergedIDs: from, Moved: map[string]int{}, Filled: []string{}}
	err = r.WithinTx(ctx, func(ctx context.Context) error {
		names, err := r.lockForMerge(ctx, "crm_accounts", survivor, from, in.ScopeOwner)
		if err != nil {
			return err
		}
		survivorName := names[survivor]

		for _, f := range []struct{ col, blank string }{
			{"country", blankText}, {"segment", blankText}, {"owner", blankText},
			{"value_display", blankText}, {"value_amount", blankNull}, {"value_currency", blankText},
			{"credit_limit", blankZero}, {"email", blankText}, {"phone", blankText},
			{"address", blankText}, {"latitude", blankNull}, {"longitude", blankNull},
			{"dms_ref", blankText}, {"billing_org_id", blankText},
			{"billing_identity_id", blankText}, {"finance_customer_ref", blankText},
		} {
			ok, err := r.fillColumn(ctx, "crm_accounts", f.col, f.blank, survivor, from)
			if err != nil {
				return err
			}
			if ok {
				res.Filled = append(res.Filled, f.col)
			}
		}
		// attrs (custom field values): keys the survivor lacks come from the
		// duplicates, earlier from_ids first; the survivor's own keys win.
		for _, id := range from {
			if _, err := r.db(ctx).Exec(ctx, `
				UPDATE crm_accounts s SET attrs = d.attrs || s.attrs
				FROM crm_accounts d
				WHERE s.id = $1 AND d.id = $2
				  AND jsonb_typeof(d.attrs) = 'object' AND jsonb_typeof(s.attrs) = 'object'`, survivor, id); err != nil {
				return fmt.Errorf("merge attrs: %w", err)
			}
		}
		if _, err := r.db(ctx).Exec(ctx, `
			UPDATE crm_accounts SET dms_bridged = TRUE
			WHERE id = $1 AND NOT dms_bridged
			  AND EXISTS (SELECT 1 FROM crm_accounts WHERE id = ANY($2::uuid[]) AND dms_bridged)`,
			survivor, from); err != nil {
			return fmt.Errorf("fill dms_bridged: %w", err)
		}

		for _, t := range accountRefTables {
			q := `UPDATE ` + t.table + ` SET account_id = $1 WHERE account_id = ANY($2::uuid[])`
			args := []any{survivor, from}
			if t.hasName {
				q = `UPDATE ` + t.table + ` SET account_id = $1, account_name = $3 WHERE account_id = ANY($2::uuid[])`
				args = append(args, survivorName)
			}
			tag, err := r.db(ctx).Exec(ctx, q, args...)
			if err != nil {
				return fmt.Errorf("repoint %s: %w", t.table, err)
			}
			res.Moved[refKey(t.table)] = int(tag.RowsAffected())
		}
		n, err := r.repointExternalRefs(ctx, survivor, from)
		if err != nil {
			return err
		}
		res.Moved["external_refs"] = n

		// The party code is unique, so it can only move once the duplicate
		// holding it is gone.
		var code string
		if err := r.db(ctx).QueryRow(ctx, `
			SELECT COALESCE(d.code, '') FROM crm_accounts d
			JOIN unnest($1::uuid[]) WITH ORDINALITY AS u(id, ord) ON d.id = u.id
			WHERE COALESCE(btrim(d.code), '') <> '' ORDER BY u.ord LIMIT 1`, from).Scan(&code); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("load duplicate code: %w", err)
		}
		fromLabels := r.AuditLabels(ctx, "account", from) // before the rows are gone
		if _, err := r.db(ctx).Exec(ctx, `DELETE FROM crm_accounts WHERE id = ANY($1::uuid[])`, from); err != nil {
			return fmt.Errorf("delete merged accounts: %w", err)
		}
		if code != "" {
			tag, err := r.db(ctx).Exec(ctx,
				`UPDATE crm_accounts SET code = $2 WHERE id = $1 AND COALESCE(btrim(code), '') = ''`, survivor, code)
			if err != nil {
				return fmt.Errorf("fill code: %w", err)
			}
			if tag.RowsAffected() > 0 {
				res.Filled = append(res.Filled, "code")
			}
		}
		if _, err := r.db(ctx).Exec(ctx, `UPDATE crm_accounts SET updated_at = NOW() WHERE id = $1`, survivor); err != nil {
			return err
		}
		_, err = r.AppendAudit(ctx, "AccountsMerged", mergeAuditDetail("account", r.AuditLabel(ctx, "account", survivor), fromLabels, res), in.Actor)
		return err
	})
	if err != nil {
		return MergeResult{}, err
	}
	return res, nil
}

// MergeContacts folds the from-contacts into the survivor. The survivor keeps
// its own customer; activities, tickets and journey enrolments move to it.
func (r *Repository) MergeContacts(ctx context.Context, in MergeInput) (MergeResult, error) {
	survivor, from, err := validateMerge(in)
	if err != nil {
		return MergeResult{}, err
	}
	res := MergeResult{SurvivorID: survivor, MergedIDs: from, Moved: map[string]int{}, Filled: []string{}}
	err = r.WithinTx(ctx, func(ctx context.Context) error {
		if _, err := r.lockForMerge(ctx, "crm_contacts", survivor, from, in.ScopeOwner); err != nil {
			return err
		}
		for _, col := range []string{"title", "email", "phone", "buyer_role", "owner"} {
			ok, err := r.fillColumn(ctx, "crm_contacts", col, blankText, survivor, from)
			if err != nil {
				return err
			}
			if ok {
				res.Filled = append(res.Filled, col)
			}
		}
		// attrs: keys the survivor lacks come from the duplicates, earlier
		// from_ids first; the survivor's own keys always win.
		for _, id := range from {
			if _, err := r.db(ctx).Exec(ctx, `
				UPDATE crm_contacts s SET attrs = d.attrs || s.attrs
				FROM crm_contacts d
				WHERE s.id = $1 AND d.id = $2
				  AND jsonb_typeof(d.attrs) = 'object' AND jsonb_typeof(s.attrs) = 'object'`, survivor, id); err != nil {
				return fmt.Errorf("merge attrs: %w", err)
			}
		}
		if _, err := r.db(ctx).Exec(ctx, `
			UPDATE crm_contacts SET is_primary = TRUE
			WHERE id = $1 AND NOT is_primary
			  AND EXISTS (SELECT 1 FROM crm_contacts WHERE id = ANY($2::uuid[]) AND is_primary)`,
			survivor, from); err != nil {
			return fmt.Errorf("fill is_primary: %w", err)
		}
		for _, t := range contactRefTables {
			tag, err := r.db(ctx).Exec(ctx,
				`UPDATE `+t+` SET contact_id = $1 WHERE contact_id = ANY($2::uuid[])`, survivor, from)
			if err != nil {
				return fmt.Errorf("repoint %s: %w", t, err)
			}
			res.Moved[refKey(t)] = int(tag.RowsAffected())
		}
		// One person must not run through the same journey twice: keep the
		// earliest active enrolment per journey and cancel the rest.
		if _, err := r.db(ctx).Exec(ctx, `
			UPDATE crm_journey_enrollments e SET status = 'cancelled', updated_at = NOW()
			WHERE e.contact_id = $1 AND e.status = 'active'
			  AND EXISTS (
			    SELECT 1 FROM crm_journey_enrollments o
			    WHERE o.contact_id = $1 AND o.journey_id = e.journey_id AND o.status = 'active'
			      AND (o.enrolled_at, o.id) < (e.enrolled_at, e.id))`, survivor); err != nil {
			return fmt.Errorf("dedupe journey enrolments: %w", err)
		}
		n, err := r.repointExternalRefs(ctx, survivor, from)
		if err != nil {
			return err
		}
		res.Moved["external_refs"] = n
		fromLabels := r.AuditLabels(ctx, "contact", from) // before the rows are gone
		if _, err := r.db(ctx).Exec(ctx, `DELETE FROM crm_contacts WHERE id = ANY($1::uuid[])`, from); err != nil {
			return fmt.Errorf("delete merged contacts: %w", err)
		}
		if _, err := r.db(ctx).Exec(ctx, `UPDATE crm_contacts SET updated_at = NOW() WHERE id = $1`, survivor); err != nil {
			return err
		}
		_, err = r.AppendAudit(ctx, "ContactsMerged", mergeAuditDetail("contact", r.AuditLabel(ctx, "contact", survivor), fromLabels, res), in.Actor)
		return err
	})
	if err != nil {
		return MergeResult{}, err
	}
	return res, nil
}

// mergeAuditDetail is the human-readable audit line for a merge. survivor
// and from are labels (AuditLabel), not ids.
func mergeAuditDetail(entity, survivor string, from []string, res MergeResult) string {
	keys := make([]string, 0, len(res.Moved))
	for k, v := range res.Moved {
		if v > 0 {
			keys = append(keys, fmt.Sprintf("%s=%d", k, v))
		}
	}
	sort.Strings(keys)
	moved := "nothing"
	if len(keys) > 0 {
		moved = strings.Join(keys, ", ")
	}
	filled := "none"
	if len(res.Filled) > 0 {
		filled = strings.Join(res.Filled, ", ")
	}
	return fmt.Sprintf("merged %s %s into %s; moved %s; filled %s",
		entity, strings.Join(from, ", "), survivor, moved, filled)
}
