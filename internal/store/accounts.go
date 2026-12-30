package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	platformdb "github.com/alvor-technologies/iag-platform-go/db"

	"github.com/iag/crm/backend/internal/models"
)

// resolveAccountID looks up an account id by exact name. It returns ("", nil)
// when no account matches, so the caller stores a null FK; a real query error is
// propagated instead of being silently swallowed into a dangling reference.
func (r *Repository) resolveAccountID(ctx context.Context, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", nil
	}
	var id string
	err := r.db(ctx).QueryRow(ctx, `SELECT id FROM crm_accounts WHERE name = $1 LIMIT 1`, name).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("resolve account by name: %w", err)
	}
	return id, nil
}

// requireAccountRef resolves account_id + display name for edges that must
// belong to a real customer (contacts, quotes, tickets). Empty or unmatched
// input is ErrInvalidInput — never a silent null FK.
func (r *Repository) requireAccountRef(ctx context.Context, accountID, accountName string) (id, name string, err error) {
	id = strings.TrimSpace(accountID)
	name = strings.TrimSpace(accountName)
	if id == "" && name == "" {
		return "", "", fmt.Errorf("%w: account is required", ErrInvalidInput)
	}
	if id == "" {
		aid, err := r.resolveAccountID(ctx, name)
		if err != nil {
			return "", "", err
		}
		if aid == "" {
			return "", "", fmt.Errorf("%w: account %q not found", ErrInvalidInput, name)
		}
		return aid, name, nil
	}
	if name == "" {
		err := r.db(ctx).QueryRow(ctx, `SELECT name FROM crm_accounts WHERE id = $1`, id).Scan(&name)
		if errors.Is(err, pgx.ErrNoRows) || name == "" {
			return "", "", fmt.Errorf("%w: account_id %q not found", ErrInvalidInput, id)
		}
		if err != nil {
			return "", "", fmt.Errorf("load account name: %w", err)
		}
	}
	return id, name, nil
}

// resolveContactID and resolveDealID are resolveAccountID for the other two
// typed references an activity or ticket can carry. The record clients have
// one string per field and no id picker, so a name is what arrives; an
// unmatched name leaves the link empty rather than failing, exactly as the
// account resolver does.
func (r *Repository) resolveContactID(ctx context.Context, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", nil
	}
	var id string
	err := r.db(ctx).QueryRow(ctx, `SELECT id FROM crm_contacts WHERE name = $1 ORDER BY updated_at DESC LIMIT 1`, name).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("resolve contact by name: %w", err)
	}
	return id, nil
}

func (r *Repository) resolveDealID(ctx context.Context, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", nil
	}
	var id string
	err := r.db(ctx).QueryRow(ctx, `SELECT id FROM crm_deals WHERE name = $1 OR ref = $1 ORDER BY (ref = $1) DESC NULLS LAST, updated_at DESC LIMIT 1`, name).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("resolve deal by name: %w", err)
	}
	return id, nil
}

// requireContactBelongsToAccount ensures a linked contact is under the same
// customer as the ticket/quote parent (Dynamics-style contact-org check).
func (r *Repository) requireContactBelongsToAccount(ctx context.Context, contactID, accountID string) error {
	contactID = strings.TrimSpace(contactID)
	accountID = strings.TrimSpace(accountID)
	if contactID == "" || accountID == "" {
		return nil
	}
	var contactAccount string
	err := r.db(ctx).QueryRow(ctx, `SELECT COALESCE(account_id::text, '') FROM crm_contacts WHERE id = $1`, contactID).Scan(&contactAccount)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: contact %q not found", ErrInvalidInput, contactID)
	}
	if err != nil {
		return fmt.Errorf("load contact account: %w", err)
	}
	if contactAccount != accountID {
		return fmt.Errorf("%w: contact does not belong to account", ErrInvalidInput)
	}
	return nil
}

// resolveLinks fills contact_id / deal_id from their names when the ids were
// not sent. Shared by the activity and ticket create paths.
func (r *Repository) resolveLinks(ctx context.Context, contactID, contactName, dealID, dealName string) (string, string, error) {
	var err error
	if contactID == "" && contactName != "" {
		if contactID, err = r.resolveContactID(ctx, contactName); err != nil {
			return "", "", err
		}
	}
	if dealID == "" && dealName != "" {
		if dealID, err = r.resolveDealID(ctx, dealName); err != nil {
			return "", "", err
		}
	}
	return contactID, dealID, nil
}

// patchLinks appends the contact/deal SET clauses for a sparse PATCH: an id
// key is written as sent, a name key is resolved first. Returns the next
// placeholder index.
func (r *Repository) patchLinks(ctx context.Context, patch map[string]any, sets *[]string, args *[]any, i int) (int, error) {
	for _, link := range []struct{ idKey, nameKey, col string; resolve func(context.Context, string) (string, error) }{
		{"contact_id", "contact", "contact_id", r.resolveContactID},
		{"deal_id", "deal", "deal_id", r.resolveDealID},
	} {
		var id string
		var set bool
		if v, ok := patch[link.idKey].(string); ok {
			id, set = v, true
		} else if v, ok := patch[link.nameKey].(string); ok {
			resolved, err := link.resolve(ctx, v)
			if err != nil {
				return i, err
			}
			id, set = resolved, true
		}
		if !set {
			continue
		}
		*sets = append(*sets, fmt.Sprintf("%s = $%d", link.col, i))
		*args = append(*args, nullStr(id))
		i++
	}
	return i, nil
}

// linkNames maps a set of ids in one table to their names in one query.
func (r *Repository) linkNames(ctx context.Context, table string, ids []string) (map[string]string, error) {
	out := map[string]string{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := r.db(ctx).Query(ctx, `SELECT id::text, name FROM `+table+` WHERE id::text = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		out[id] = name
	}
	return out, rows.Err()
}

// fillActivityLinks and fillTicketLinks put contact_name / deal_name on the
// read model. Two queries per list, none per row; a failure leaves the names
// blank rather than failing the read, because the ids are still there.
func (r *Repository) fillActivityLinks(ctx context.Context, items []models.Activity) {
	var contactIDs, dealIDs []string
	for _, a := range items {
		if a.ContactID != "" {
			contactIDs = append(contactIDs, a.ContactID)
		}
		if a.DealID != "" {
			dealIDs = append(dealIDs, a.DealID)
		}
	}
	contacts, _ := r.linkNames(ctx, "crm_contacts", contactIDs)
	deals, _ := r.linkNames(ctx, "crm_deals", dealIDs)
	for i := range items {
		items[i].ContactName = contacts[items[i].ContactID]
		items[i].DealName = deals[items[i].DealID]
	}
}

func (r *Repository) fillTicketLinks(ctx context.Context, items []models.Ticket) {
	var contactIDs, dealIDs []string
	for _, t := range items {
		if t.ContactID != "" {
			contactIDs = append(contactIDs, t.ContactID)
		}
		if t.DealID != "" {
			dealIDs = append(dealIDs, t.DealID)
		}
	}
	contacts, _ := r.linkNames(ctx, "crm_contacts", contactIDs)
	deals, _ := r.linkNames(ctx, "crm_deals", dealIDs)
	for i := range items {
		items[i].ContactName = contacts[items[i].ContactID]
		items[i].DealName = deals[items[i].DealID]
	}
}

type Repository struct {
	pool     *pgxpool.Pool
	tokenKey []byte
	// apiAudit batches crm_api_audit rows; see LogAPIRequest. Nil when the
	// repository has no pool (unit tests), which makes LogAPIRequest a no-op.
	apiAudit *platformdb.BatchWriter
}

func New(pool *pgxpool.Pool, opts ...Option) *Repository {
	r := &Repository{pool: pool}
	if pool != nil {
		r.apiAudit = newAPIAuditWriter(pool)
	}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

func (r *Repository) Ping(ctx context.Context) error {
	return r.pool.Ping(ctx)
}

func (r *Repository) IsEmpty(ctx context.Context) (bool, error) {
	var n int
	err := r.db(ctx).QueryRow(ctx, `SELECT COUNT(*)::int FROM crm_accounts`).Scan(&n)
	return n == 0, err
}

// NewID mints a primary key. CRM used to draw prefixed, sequential ids from
// crm_id_counters (CRM-0500, LEAD-0200); ids are uuid across the platform now,
// so the counter table and its prefixes are gone.
func (r *Repository) NewID() string {
	return uuid.NewString()
}

type ListOpts struct {
	Limit  int
	Offset int
	// Owner is the caller's own filter, straight from ?owner=. It narrows a
	// result set; it must never be able to widen one.
	Owner  string
	Stage  string
	Status string
	Search string
	Type   string
	// Record-scoped timeline filters (activities 360).
	AccountID string
	DealID    string
	ContactID string
	// LeadID scopes activities logged against a lead via attrs.lead_id
	// (crm_activities has no promoted lead_id column).
	LeadID string

	// ScopeOwner is the ENFORCED visibility boundary, set from the caller's
	// identity and never from request input.
	//
	// It is deliberately a separate field from Owner. Scoping used to work by
	// defaulting Owner to the caller's email when the query string had not
	// supplied one — which meant a sales rep could pass ?owner=someone@else and
	// read another rep's records, because the parameter the scope relied on was
	// the same one the caller controlled. Keeping them apart means the two are
	// ANDed: a rep may filter within their own records, and cannot escape them.
	ScopeOwner string
}

// applyScope appends the enforced owner predicate to a query's WHERE clause.
//
// Every list over an owner-bearing sales table calls this. It is a no-op when
// no scope is set (managers, superusers, service callers), so the same query
// serves both cases without a second code path to keep in sync.
func applyScope(opts ListOpts, col string, where []string, args []any, i *int) ([]string, []any) {
	if opts.ScopeOwner == "" {
		return where, args
	}
	where = append(where, fmt.Sprintf("%s = $%d", col, *i))
	args = append(args, opts.ScopeOwner)
	*i++
	return where, args
}

// applyActivityScope is applyScope for crm_activities: owned by the caller,
// or on an account the caller owns. See ListActivities for why.
func applyActivityScope(opts ListOpts, where []string, args []any, i *int) ([]string, []any) {
	if opts.ScopeOwner == "" {
		return where, args
	}
	where = append(where, fmt.Sprintf(
		"(owner = $%d OR account_id IN (SELECT id FROM crm_accounts WHERE owner = $%d))", *i, *i))
	args = append(args, opts.ScopeOwner)
	*i++
	return where, args
}

// AccountOwner returns the owner of an account, or "" when the id is blank
// or unknown. Used by the single-record fetch to apply the activity scope.
func (r *Repository) AccountOwner(ctx context.Context, accountID string) string {
	if accountID == "" {
		return ""
	}
	var owner string
	if err := r.db(ctx).QueryRow(ctx, `SELECT owner FROM crm_accounts WHERE id::text = $1`, accountID).Scan(&owner); err != nil {
		return ""
	}
	return owner
}

// ClampLimit is the page size a list query will actually apply: the default
// when none was asked for, and the ceiling when too much was.
//
// Exported so the handler can report the effective limit rather than the
// requested one. `meta.limit` echoing an unclamped 500 tells a paging client it
// received 500 rows when the store returned 200, and it advances its offset by
// 500 — silently skipping 300 records on every page.
func ClampLimit(limit int) int {
	if limit <= 0 {
		return 50
	}
	if limit > 200 {
		return 200
	}
	return limit
}

func clampLimit(limit int) int { return ClampLimit(limit) }

func relativeTouch(t time.Time) string {
	diff := time.Since(t)
	switch {
	case diff < time.Minute:
		return "just now"
	case diff < time.Hour:
		return fmt.Sprintf("%dm ago", int(diff.Minutes()))
	case diff < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(diff.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(diff.Hours()/24))
	}
}

func scanAccount(row pgx.Row) (models.Account, error) {
	var a models.Account
	var amount *float64
	var currency *string
	var creditLimit *float64
	var code *string
	var billingOrg, billingID, financeRef *string
	// dms_ref, email, phone and address are all nullable, and CreateAccount
	// writes NULL into dms_ref for any account with no DMS reference
	// (nullStr turns "" into nil). Scanning NULL into a plain string errors, and
	// a scan error on one row fails the whole query — so a single account
	// created without a DMS ref would have taken down GET /accounts for
	// everyone, not just its own record. The billing columns beside them were
	// already read this way; these four were not.
	var dmsRef, email, phone, address *string
	var lat, lng *float64
	var attrs []byte
	err := row.Scan(
		&a.ID, &code, &a.Name, &a.Type, &a.Country, &a.Segment, &a.Owner,
		&a.Value, &amount, &currency, &creditLimit, &a.Health, &a.Status, &a.Bridged,
		&dmsRef, &email, &phone, &address, &lat, &lng,
		&billingOrg, &billingID, &financeRef, &attrs,
		&a.LastTouchAt, &a.CreatedAt, &a.UpdatedAt,
	)
	a.Attrs = decodeAttrs(attrs)
	if code != nil {
		a.Code = *code
	}
	if currency != nil {
		a.Currency = *currency
	}
	if creditLimit != nil {
		a.LegacyCreditLimit = *creditLimit
	}
	if dmsRef != nil {
		a.DmsRef = *dmsRef
	}
	if email != nil {
		a.Email = *email
	}
	if phone != nil {
		a.Phone = *phone
	}
	if address != nil {
		a.Address = *address
	}
	a.Latitude = lat
	a.Longitude = lng
	if billingOrg != nil {
		a.BillingOrgID = *billingOrg
	}
	if billingID != nil {
		a.BillingIdentityID = *billingID
	}
	if financeRef != nil {
		a.FinanceCustomerRef = *financeRef
	}
	if err != nil {
		return a, err
	}
	a.LastTouch = relativeTouch(a.LastTouchAt)
	return a, nil
}

// accountCodePrefix starts the codes CRM gives its customers. It is not CUS-:
// Finance numbers its own customers CUS-0001 onwards, and a CRM customer is
// linked to a Finance one by a person, never by code. Sharing the series would
// give two different companies the same code.
const accountCodePrefix = "CRM-"

// ErrAccountCodeTaken is a code another customer already has.
var ErrAccountCodeTaken = errors.New("another customer already has this code")

// nextAccountCode gives the next CRM-0001 customer code: one above the highest
// used. It must run inside the transaction that inserts the customer. The lock
// makes a second save wait until the first has committed, so two saves at the
// same moment cannot get the same code. Codes of more than nine digits are
// left out, so one very long typed code cannot stop the numbering.
func (r *Repository) nextAccountCode(ctx context.Context) (string, error) {
	if _, err := r.db(ctx).Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('crm:account-code'))`); err != nil {
		return "", err
	}
	var last int64
	err := r.db(ctx).QueryRow(ctx, `
		SELECT COALESCE(MAX(substr(btrim(code), $2)::bigint), 0)
		FROM crm_accounts
		WHERE btrim(code) ~* $1
	`, "^"+accountCodePrefix+"[0-9]{1,9}$", len(accountCodePrefix)+1).Scan(&last)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s%04d", accountCodePrefix, last+1), nil
}

// accountCodeError names a clash on the customer code as ErrAccountCodeTaken.
func accountCodeError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "crm_accounts_code_uidx" {
		return ErrAccountCodeTaken
	}
	return err
}

func (r *Repository) ListAccounts(ctx context.Context, opts ListOpts) ([]models.Account, int, error) {
	opts.Limit = clampLimit(opts.Limit)
	where := []string{"1=1"}
	args := []any{}
	i := 1
	where, args = applyScope(opts, "owner", where, args, &i)
	if opts.Owner != "" {
		where = append(where, fmt.Sprintf("owner = $%d", i))
		args = append(args, opts.Owner)
		i++
	}
	if opts.Status != "" {
		where = append(where, fmt.Sprintf("status = $%d", i))
		args = append(args, opts.Status)
		i++
	}
	if opts.Search != "" {
		where = append(where, fmt.Sprintf("(name ILIKE $%d OR segment ILIKE $%d OR code ILIKE $%d)", i, i, i))
		args = append(args, "%"+opts.Search+"%")
		i++
	}
	whereSQL := strings.Join(where, " AND ")

	var total int
	if err := r.db(ctx).QueryRow(ctx, "SELECT COUNT(*)::int FROM crm_accounts WHERE "+whereSQL, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	args = append(args, opts.Limit, opts.Offset)
	rows, err := r.db(ctx).Query(ctx, `
		SELECT id, code, name, account_type, country, segment, owner, value_display,
		       value_amount, value_currency, credit_limit, health_score, status, dms_bridged,
		       dms_ref, email, phone, address, latitude, longitude,
		       billing_org_id, billing_identity_id, finance_customer_ref, attrs,
		       last_touch_at, created_at, updated_at
		FROM crm_accounts
		WHERE `+whereSQL+`
		ORDER BY last_touch_at DESC
		LIMIT $`+fmt.Sprint(i)+` OFFSET $`+fmt.Sprint(i+1), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var out []models.Account
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, a)
	}
	return out, total, rows.Err()
}

func (r *Repository) GetAccount(ctx context.Context, id string) (models.Account, error) {
	row := r.db(ctx).QueryRow(ctx, `
		SELECT id, code, name, account_type, country, segment, owner, value_display,
		       value_amount, value_currency, credit_limit, health_score, status, dms_bridged,
		       dms_ref, email, phone, address, latitude, longitude,
		       billing_org_id, billing_identity_id, finance_customer_ref, attrs,
		       last_touch_at, created_at, updated_at
		FROM crm_accounts WHERE id = $1
	`, id)
	return scanAccount(row)
}

type AccountInput struct {
	Name               string   `json:"name"`
	Code               string   `json:"code"`
	Type               string   `json:"type"`
	Country            string   `json:"country"`
	Segment            string   `json:"segment"`
	Owner              string   `json:"owner"`
	Value              string   `json:"value"`
	Health             int      `json:"health"`
	Status             string   `json:"status"`
	Bridged            bool     `json:"bridged"`
	Email              string   `json:"email"`
	Phone              string   `json:"phone"`
	Address            string   `json:"address"`
	Latitude           *float64 `json:"latitude"`
	Longitude          *float64 `json:"longitude"`
	DmsRef             string   `json:"dms_ref"`
	BillingOrgID       string   `json:"billing_org_id"`
	BillingIdentityID  string   `json:"billing_identity_id"`
	FinanceCustomerRef string   `json:"finance_customer_ref"`
	Amount             float64  `json:"amount"`
	Currency           string   `json:"currency"`
	// Attrs carries custom field values. See db/migrations/0026_sales_setup.sql.
	Attrs map[string]any `json:"attrs"`
}

// CreateAccount saves a new customer. A blank code is given the next number.
func (r *Repository) CreateAccount(ctx context.Context, in AccountInput) (models.Account, error) {
	var out models.Account
	err := r.WithinTx(ctx, func(ctx context.Context) error {
		var err error
		out, err = r.createAccount(ctx, in)
		return err
	})
	return out, err
}

func (r *Repository) createAccount(ctx context.Context, in AccountInput) (models.Account, error) {
	id := r.NewID()
	now := time.Now().UTC()
	if in.Status == "" {
		in.Status = models.AccountStatusActive
	}
	if in.Type == "" {
		in.Type = "Export"
	}
	code := strings.TrimSpace(in.Code)
	if code == "" {
		minted, err := r.nextAccountCode(ctx)
		if err != nil {
			return models.Account{}, err
		}
		code = minted
	}
	_, err := r.db(ctx).Exec(ctx, `
		INSERT INTO crm_accounts (
			id, code, name, account_type, country, segment, owner, value_display,
			value_amount, value_currency, health_score, status, dms_bridged,
			dms_ref, email, phone, address, latitude, longitude,
			billing_org_id, billing_identity_id, finance_customer_ref, attrs,
			last_touch_at, created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$24,$23,$23,$23)
	`, id, code, in.Name, in.Type, in.Country, in.Segment, in.Owner, in.Value,
		nullFloat(in.Amount), nullStr(in.Currency), in.Health, in.Status, in.Bridged,
		nullStr(in.DmsRef), in.Email, in.Phone, in.Address, in.Latitude, in.Longitude,
		nullStr(in.BillingOrgID), nullStr(in.BillingIdentityID), nullStr(in.FinanceCustomerRef), now,
		encodeAttrs(in.Attrs))
	if err != nil {
		return models.Account{}, accountCodeError(err)
	}
	return r.GetAccount(ctx, id)
}

func (r *Repository) PatchAccount(ctx context.Context, id string, patch map[string]any) (models.Account, error) {
	sets := []string{"updated_at = NOW()"}
	args := []any{}
	i := 1
	add := func(col string, val any) {
		sets = append(sets, fmt.Sprintf("%s = $%d", col, i))
		args = append(args, val)
		i++
	}
	if v, ok := patch["name"].(string); ok {
		add("name", v)
	}
	if v, ok := patch["code"].(string); ok {
		add("code", strings.TrimSpace(v))
	}
	if v, ok := patch["type"].(string); ok {
		add("account_type", v)
	}
	if v, ok := patch["currency"].(string); ok {
		add("value_currency", nullStr(v))
	}
	if v, ok := patch["country"].(string); ok {
		add("country", v)
	}
	if v, ok := patch["segment"].(string); ok {
		add("segment", v)
	}
	if v, ok := patch["owner"].(string); ok {
		add("owner", v)
	}
	if v, ok := patch["value"].(string); ok {
		add("value_display", v)
	}
	if v, ok := patch["health"].(float64); ok {
		add("health_score", int(v))
	}
	if v, ok := patch["status"].(string); ok {
		add("status", v)
	}
	if v, ok := patch["bridged"].(bool); ok {
		add("dms_bridged", v)
	}
	if v, ok := patch["billing_org_id"].(string); ok {
		add("billing_org_id", v)
	}
	if v, ok := patch["billing_identity_id"].(string); ok {
		add("billing_identity_id", v)
	}
	if v, ok := patch["finance_customer_ref"].(string); ok {
		add("finance_customer_ref", v)
	}
	if v, ok := patch["email"].(string); ok {
		add("email", v)
	}
	if v, ok := patch["phone"].(string); ok {
		add("phone", v)
	}
	if v, ok := patch["address"].(string); ok {
		add("address", v)
	}
	if _, ok := patch["latitude"]; ok {
		add("latitude", floatPtrFromPatch(patch["latitude"]))
	}
	if _, ok := patch["longitude"]; ok {
		add("longitude", floatPtrFromPatch(patch["longitude"]))
	}
	if attrs, ok := patchAttrs(patch); ok {
		sets = append(sets, attrs.SetExpr(i))
		args = append(args, attrs.Arg())
		i++
	}
	if len(sets) == 1 {
		return r.GetAccount(ctx, id)
	}
	args = append(args, id)
	_, err := r.db(ctx).Exec(ctx, `UPDATE crm_accounts SET `+strings.Join(sets, ", ")+` WHERE id = $`+fmt.Sprint(i), args...)
	if err != nil {
		return models.Account{}, accountCodeError(err)
	}
	return r.GetAccount(ctx, id)
}

// DeleteAccount removes an account nothing depends on. Contacts, quotes and
// tickets hold account_id NOT NULL ON DELETE RESTRICT (migration 0017), so an
// account with any of them returns a *ReferencedError naming what is left
// instead of a foreign-key failure. An account with deals or outlets, or one
// linked to a distribution outlet (dms_ref), is refused too: those links are
// ON DELETE SET NULL or live in DMS, so the delete would quietly orphan them.
// Such a customer is set inactive instead. An unknown id is pgx.ErrNoRows.
//
// The row lock conflicts with the FOR KEY SHARE lock a concurrent insert of a
// child row takes on its parent, so a reference cannot appear between the
// count and the delete.
func (r *Repository) DeleteAccount(ctx context.Context, id string) error {
	if !isUUID(id) {
		return pgx.ErrNoRows
	}
	return r.WithinTx(ctx, func(ctx context.Context) error {
		var dmsRef string
		if err := r.db(ctx).QueryRow(ctx,
			`SELECT COALESCE(dms_ref, '') FROM crm_accounts WHERE id = $1 FOR UPDATE`, id).Scan(&dmsRef); err != nil {
			return err
		}
		refs := accountRefs{DMSLinked: strings.TrimSpace(dmsRef) != ""}
		if err := r.db(ctx).QueryRow(ctx, `
			SELECT (SELECT count(*) FROM crm_contacts WHERE account_id = $1),
			       (SELECT count(*) FROM crm_quotes   WHERE account_id = $1),
			       (SELECT count(*) FROM crm_tickets  WHERE account_id = $1),
			       (SELECT count(*) FROM crm_deals    WHERE account_id = $1),
			       (SELECT count(*) FROM crm_outlets  WHERE account_id = $1)
			     + (SELECT count(*) FROM crm_loyalty_outlets WHERE account_id = $1)`, id).
			Scan(&refs.Contacts, &refs.Quotes, &refs.Tickets, &refs.Deals, &refs.Outlets); err != nil {
			return err
		}
		if refs.any() {
			return accountReferencedError(refs)
		}
		tag, err := r.db(ctx).Exec(ctx, `DELETE FROM crm_accounts WHERE id = $1`, id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return pgx.ErrNoRows
		}
		return nil
	})
}

func scanContact(row pgx.Row) (models.Contact, error) {
	var c models.Contact
	var accountID *string
	var attrs []byte
	err := row.Scan(
		&c.ID, &accountID, &c.Account, &c.Name, &c.Title, &c.Email, &c.Phone,
		&c.BuyerRole, &c.Owner, &c.Primary, &c.Status, &attrs, &c.CreatedAt, &c.UpdatedAt,
	)
	c.Attrs = decodeAttrs(attrs)
	if err != nil {
		return c, err
	}
	if accountID != nil {
		c.AccountID = *accountID
	}
	return c, nil
}

func (r *Repository) ListContacts(ctx context.Context, opts ListOpts) ([]models.Contact, int, error) {
	opts.Limit = clampLimit(opts.Limit)
	where := []string{"1=1"}
	args := []any{}
	i := 1
	where, args = applyScope(opts, "owner", where, args, &i)
	if opts.Owner != "" {
		where = append(where, fmt.Sprintf("owner = $%d", i))
		args = append(args, opts.Owner)
		i++
	}
	if opts.Search != "" {
		where = append(where, fmt.Sprintf("(name ILIKE $%d OR email ILIKE $%d OR account_name ILIKE $%d)", i, i, i))
		args = append(args, "%"+opts.Search+"%")
		i++
	}
	if opts.AccountID != "" {
		where = append(where, fmt.Sprintf("account_id = $%d", i))
		args = append(args, opts.AccountID)
		i++
	}
	whereSQL := strings.Join(where, " AND ")
	var total int
	if err := r.db(ctx).QueryRow(ctx, "SELECT COUNT(*)::int FROM crm_contacts WHERE "+whereSQL, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	args = append(args, opts.Limit, opts.Offset)
	rows, err := r.db(ctx).Query(ctx, `
		SELECT id, account_id, account_name, name, title, email, phone, buyer_role, owner, is_primary, status, attrs, created_at, updated_at
		FROM crm_contacts WHERE `+whereSQL+` ORDER BY name LIMIT $`+fmt.Sprint(i)+` OFFSET $`+fmt.Sprint(i+1), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []models.Contact
	for rows.Next() {
		c, err := scanContact(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, c)
	}
	return out, total, rows.Err()
}

func (r *Repository) GetContact(ctx context.Context, id string) (models.Contact, error) {
	row := r.db(ctx).QueryRow(ctx, `
		SELECT id, account_id, account_name, name, title, email, phone, buyer_role, owner, is_primary, status, attrs, created_at, updated_at
		FROM crm_contacts WHERE id = $1
	`, id)
	return scanContact(row)
}

type ContactInput struct {
	Name      string `json:"name"`
	Title     string `json:"title"`
	Account   string `json:"account"`
	AccountID string `json:"account_id"`
	Email     string `json:"email"`
	Phone     string `json:"phone"`
	Owner     string `json:"owner"`
	BuyerRole string `json:"buyer_role"`
	Primary   bool   `json:"primary"`
	// Status is active/inactive; blank defaults to active.
	Status string `json:"status"`
	// Attrs carries client fields with no promoted column (notes).
	// See db/migrations/0008_entity_attrs.sql.
	Attrs map[string]any `json:"attrs"`
}

func (r *Repository) CreateContact(ctx context.Context, in ContactInput) (models.Contact, error) {
	id := r.NewID()
	accountID, accountName, err := r.requireAccountRef(ctx, in.AccountID, in.Account)
	if err != nil {
		return models.Contact{}, err
	}
	if in.Status == "" {
		in.Status = models.ContactStatusActive
	}
	now := time.Now().UTC()
	_, err = r.db(ctx).Exec(ctx, `
		INSERT INTO crm_contacts (id, account_id, account_name, name, title, email, phone, buyer_role, owner, is_primary, status, attrs, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$13)
	`, id, accountID, accountName, in.Name, in.Title, in.Email, in.Phone, in.BuyerRole, in.Owner, in.Primary, in.Status,
		encodeAttrs(in.Attrs), now)
	if err != nil {
		return models.Contact{}, err
	}
	return r.GetContact(ctx, id)
}

func (r *Repository) DeleteContact(ctx context.Context, id string) error {
	tag, err := r.db(ctx).Exec(ctx, `DELETE FROM crm_contacts WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return nil
}

// patchedAccountName reports the account name a sparse PATCH body sets, under
// either of the two keys that reach the same column. `account_name` wins when a
// caller sends both, matching the precedence the column allowlist uses.
func patchedAccountName(patch map[string]any) (string, bool) {
	for _, key := range []string{"account_name", "account"} {
		if v, ok := patch[key].(string); ok {
			return v, true
		}
	}
	return "", false
}

func (r *Repository) PatchContact(ctx context.Context, id string, patch map[string]any) (models.Contact, error) {
	sets := []string{}
	args := []any{id}
	i := 2
	for _, field := range []struct{ key, col string }{
		{"name", "name"}, {"title", "title"}, {"email", "email"}, {"phone", "phone"},
		{"owner", "owner"}, {"buyer_role", "buyer_role"}, {"account_name", "account_name"},
		{"status", "status"},
		// The read model exposes this column as `account`, and PatchDeal keys the
		// same column on `account`. A caller that used either of those here wrote
		// nothing and got a 200 back. Both keys are accepted; account_name wins
		// when a caller sends both.
		{"account", "account_name"},
	} {
		if v, ok := patch[field.key]; ok {
			if field.key == "account" {
				if _, dup := patch["account_name"]; dup {
					continue
				}
			}
			sets = append(sets, fmt.Sprintf("%s = $%d", field.col, i))
			args = append(args, v)
			i++
		}
	}
	if attrs, ok := patchAttrs(patch); ok {
		sets = append(sets, attrs.SetExpr(i))
		args = append(args, attrs.Arg())
		i++
	}
	// Re-point the foreign key alongside the display name — see PatchDeal for
	// why the two drifting apart is the damaging case. Contacts must stay on a
	// real customer: clearing or inventing an account name is rejected.
	if name, ok := patchedAccountName(patch); ok {
		accountID, _, err := r.requireAccountRef(ctx, "", name)
		if err != nil {
			return models.Contact{}, err
		}
		sets = append(sets, fmt.Sprintf("account_id = $%d", i))
		args = append(args, accountID)
		i++
	}
	if len(sets) == 0 {
		return r.GetContact(ctx, id)
	}
	sets = append(sets, "updated_at = NOW()")
	q := fmt.Sprintf("UPDATE crm_contacts SET %s WHERE id = $1", strings.Join(sets, ", "))
	tag, err := r.db(ctx).Exec(ctx, q, args...)
	if err != nil {
		return models.Contact{}, err
	}
	if tag.RowsAffected() == 0 {
		return models.Contact{}, pgx.ErrNoRows
	}
	return r.GetContact(ctx, id)
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullFloat(f float64) any {
	if f == 0 {
		return nil
	}
	return f
}

// floatPtrFromPatch accepts a JSON number, string number, or null and returns
// a *float64 suitable for a nullable DOUBLE PRECISION column.
func floatPtrFromPatch(raw any) any {
	if raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case float64:
		return v
	case float32:
		return float64(v)
	case int:
		return float64(v)
	case int64:
		return float64(v)
	case string:
		if strings.TrimSpace(v) == "" {
			return nil
		}
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return nil
		}
		return f
	default:
		return nil
	}
}
