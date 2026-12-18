package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type LookupItem struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Extra string `json:"extra,omitempty"`
	// Detail tells apart two records that share a label (two "Acme Ltd"
	// accounts): the account code or email, a contact's email. Empty for kinds
	// whose labels are unique by construction (the DISTINCT vocabularies).
	Detail string `json:"detail,omitempty"`
}

// LookupOpts narrows a lookup. The zero value is the historical behaviour: the
// first page of the kind in its usual order, no filter.
type LookupOpts struct {
	// Q is a case-insensitive "contains" match on the label column, plus the
	// code/email/company columns where the kind has them. Blank means no filter.
	Q string
	// Limit caps the rows returned. Zero means the kind's default; anything
	// above MaxLookupLimit is clamped to it.
	Limit int
}

// MaxLookupLimit is the most rows any single lookup call returns. A picker
// that needs a record beyond it searches with Q rather than asking for more.
const MaxLookupLimit = 200

// lookupSpec is one kind's query, split so the optional search filter and the
// limit can be added without each kind repeating them.
type lookupSpec struct {
	// cols selects exactly four text columns: id, label, extra, detail.
	cols  string
	from  string
	where string
	// order is the ORDER BY clause body. For DISTINCT ON kinds it must start
	// with the DISTINCT ON expression.
	order string
	// distinctOn, when set, makes the query SELECT DISTINCT ON (distinctOn).
	distinctOn string
	// search lists the columns Q is matched against; the first is the label,
	// which also ranks prefix matches first on non-DISTINCT kinds.
	search []string
	// limit is the default row cap when the caller sends none.
	limit int
}

func distinctVocab(col, table string, limit int) lookupSpec {
	trimmed := "TRIM(" + col + ")"
	return lookupSpec{
		cols:       trimmed + ", " + trimmed + ", '', ''",
		from:       table,
		where:      "TRIM(COALESCE(" + col + ", '')) <> ''",
		distinctOn: "LOWER(" + trimmed + ")",
		order:      "LOWER(" + trimmed + "), updated_at DESC",
		search:     []string{col},
		limit:      limit,
	}
}

var lookupSpecs = map[string]lookupSpec{
	"accounts": {
		cols:   `id, name, COALESCE(segment,''), COALESCE(NULLIF(BTRIM(code),''), NULLIF(BTRIM(email),''), '')`,
		from:   "crm_accounts",
		order:  "name",
		search: []string{"name", "code", "email"},
		limit:  200,
	},
	"contacts": {
		cols:   `id, name, COALESCE(account_name,''), COALESCE(email,'')`,
		from:   "crm_contacts",
		where:  "status <> 'inactive'",
		order:  "name",
		search: []string{"name", "email", "account_name"},
		limit:  200,
	},
	"deals": {
		cols:   `id, name, COALESCE(account_name,''), ''`,
		from:   "crm_deals",
		order:  "updated_at DESC",
		search: []string{"name", "account_name", "ref"},
		limit:  200,
	},
	"leads": {
		cols:   `id, name, COALESCE(company,''), COALESCE(email,'')`,
		from:   "crm_leads",
		order:  "updated_at DESC",
		search: []string{"name", "company", "email", "ref"},
		limit:  200,
	},
	"segments":   {cols: `id, name, '', ''`, from: "crm_segments", order: "name", search: []string{"name"}, limit: 200},
	"campaigns":  {cols: `id, name, COALESCE(campaign_type,''), ''`, from: "crm_campaigns", order: "name", search: []string{"name"}, limit: 200},
	"journeys":   {cols: `id, name, COALESCE(trigger,''), ''`, from: "crm_journeys", order: "name", search: []string{"name"}, limit: 200},
	"personas":   {cols: `id, name, COALESCE(buyer_role,''), ''`, from: "crm_personas", order: "name", search: []string{"name"}, limit: 200},
	"events":     {cols: `id, name, COALESCE(event_type,''), ''`, from: "crm_events", order: "name", search: []string{"name"}, limit: 200},
	"outlets":    {cols: `id, name, COALESCE(dms_ref,''), ''`, from: "crm_outlets", order: "name", search: []string{"name", "dms_ref"}, limit: 200},
	"contentLib": {cols: `id, name, COALESCE(asset_type,''), ''`, from: "crm_content_assets", order: "name", search: []string{"name"}, limit: 200},
	"territories": {
		// Label is the region string leads/rules match on; Extra keeps the territory name.
		// The alias matters: Postgres names an unaliased CASE after its ELSE column
		// ("name"), which made ORDER BY name ambiguous and failed every call.
		cols:   `id, CASE WHEN TRIM(region) <> '' THEN region ELSE name END AS label, name, ''`,
		from:   "crm_territories",
		order:  "name",
		search: []string{"region", "name"},
		limit:  200,
	},
	"lead_sources":    distinctVocab("source", "crm_leads", 100),
	"quote_templates": distinctVocab("template", "crm_quotes", 100),
	"incoterms":       distinctVocab("incoterms", "crm_quotes", 50),
	"payment_terms":   distinctVocab("payment_terms", "crm_quotes", 50),
}

// escapeLike makes user text literal inside an ILIKE pattern, so "50%" or
// "a_b" match those characters rather than acting as wildcards. Postgres's
// default LIKE escape character is the backslash.
func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// buildLookupSQL renders a spec plus options into SQL and its arguments.
func buildLookupSQL(spec lookupSpec, opts LookupOpts) (string, []any) {
	limit := spec.limit
	if opts.Limit > 0 {
		limit = opts.Limit
	}
	if limit > MaxLookupLimit {
		limit = MaxLookupLimit
	}

	var where []string
	if spec.where != "" {
		where = append(where, spec.where)
	}
	var args []any
	order := spec.order
	q := strings.TrimSpace(opts.Q)
	if q != "" && len(spec.search) > 0 {
		args = append(args, "%"+escapeLike(q)+"%")
		var ors []string
		for _, col := range spec.search {
			ors = append(ors, "COALESCE("+col+", '') ILIKE $1")
		}
		where = append(where, "("+strings.Join(ors, " OR ")+")")
		if spec.distinctOn == "" {
			// Names that start with what was typed come before names that merely
			// contain it — "Ac" should put "Acme" above "Bactrian".
			args = append(args, escapeLike(q)+"%")
			order = "CASE WHEN COALESCE(" + spec.search[0] + ", '') ILIKE $2 THEN 0 ELSE 1 END, " + order
		}
	}

	var b strings.Builder
	b.WriteString("SELECT ")
	if spec.distinctOn != "" {
		b.WriteString("DISTINCT ON (" + spec.distinctOn + ") ")
	}
	b.WriteString(spec.cols)
	b.WriteString(" FROM " + spec.from)
	if len(where) > 0 {
		b.WriteString(" WHERE " + strings.Join(where, " AND "))
	}
	b.WriteString(" ORDER BY " + order)
	args = append(args, limit)
	b.WriteString(fmt.Sprintf(" LIMIT $%d", len(args)))
	return b.String(), args
}

// Lookups serves picker options for one kind. Without opts it is the first
// page in the kind's usual order; opts.Q searches the whole table, which is how
// a picker reaches a record past the first page.
func (r *Repository) Lookups(ctx context.Context, kind string, opts LookupOpts) ([]LookupItem, error) {
	spec, ok := lookupSpecs[kind]
	if !ok {
		return nil, fmt.Errorf("unknown lookup kind: %s", kind)
	}
	q, args := buildLookupSQL(spec, opts)
	return r.lookupQuery(ctx, q, args...)
}

func (r *Repository) lookupQuery(ctx context.Context, q string, args ...any) ([]LookupItem, error) {
	rows, err := r.db(ctx).Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LookupItem{}
	for rows.Next() {
		var it LookupItem
		if err := rows.Scan(&it.ID, &it.Label, &it.Extra, &it.Detail); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

type NamedRow struct {
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	Extra     map[string]any `json:"extra,omitempty"`
	CreatedAt time.Time      `json:"created_at"`
	UpdatedAt time.Time      `json:"updated_at"`
}

func (r *Repository) listNamed(ctx context.Context, table string, extraCols string, limit, offset int) ([]NamedRow, int, error) {
	var total int
	if err := r.db(ctx).QueryRow(ctx, "SELECT COUNT(*)::int FROM "+table).Scan(&total); err != nil {
		return nil, 0, err
	}
	q := fmt.Sprintf(`SELECT id, name, %s, created_at, updated_at FROM %s ORDER BY created_at DESC LIMIT $1 OFFSET $2`, extraCols, table)
	rows, err := r.db(ctx).Query(ctx, q, clampLimit(limit), offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []NamedRow
	for rows.Next() {
		var row NamedRow
		var extraRaw []byte
		if err := rows.Scan(&row.ID, &row.Name, &extraRaw, &row.CreatedAt, &row.UpdatedAt); err != nil {
			return nil, 0, err
		}
		_ = json.Unmarshal(extraRaw, &row.Extra)
		out = append(out, row)
	}
	return out, total, rows.Err()
}

func (r *Repository) createNamed(ctx context.Context, table, name string, extraJSON []byte) (NamedRow, error) {
	id := r.NewID()
	now := time.Now().UTC()
	_, err := r.db(ctx).Exec(ctx,
		fmt.Sprintf(`INSERT INTO %s (id, name, extra, created_at, updated_at) VALUES ($1,$2,$3,$4,$4)`, table),
		id, name, extraJSON, now)
	if err != nil {
		// fallback for tables without generic extra column
		_, err = r.db(ctx).Exec(ctx, fmt.Sprintf(`INSERT INTO %s (id, name, created_at, updated_at) VALUES ($1,$2,$3,$3)`, table), id, name, now)
		if err != nil {
			return NamedRow{}, err
		}
	}
	return NamedRow{ID: id, Name: name, CreatedAt: now, UpdatedAt: now}, nil
}

func scanNamedExtra(row pgx.Row) (NamedRow, error) {
	var n NamedRow
	var extra []byte
	err := row.Scan(&n.ID, &n.Name, &extra, &n.CreatedAt, &n.UpdatedAt)
	if err == nil {
		_ = json.Unmarshal(extra, &n.Extra)
	}
	return n, err
}

// --- Segments ---
func (r *Repository) ListSegments(ctx context.Context, opts ListOpts) ([]map[string]any, int, error) {
	return r.listGeneric(ctx, "crm_segments", opts, "name, kind, refresh, rules, member_count")
}

func (r *Repository) CreateSegment(ctx context.Context, in map[string]any) (map[string]any, error) {
	id := r.NewID()
	_, err := r.db(ctx).Exec(ctx, `
		INSERT INTO crm_segments (id, name, kind, refresh, rules, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,NOW(),NOW())
	`, id, str(in, "name"), str(in, "kind"), str(in, "refresh"), str(in, "rules"))
	if err != nil {
		return nil, err
	}
	// Echo the stored row, not just its id: a client that renders the create
	// response (the CRM app does) showed blank kind/refresh/rules until the
	// next list read.
	return r.GetGenericRow(ctx, "crm_segments", "name, kind, refresh, rules, member_count", id)
}

func (r *Repository) ListJourneys(ctx context.Context, opts ListOpts) ([]map[string]any, int, error) {
	return r.listGeneric(ctx, "crm_journeys", opts, "name, trigger, template, goal, status, enrolled, conversion")
}

func (r *Repository) CreateJourney(ctx context.Context, in map[string]any) (map[string]any, error) {
	id := r.NewID()
	_, err := r.db(ctx).Exec(ctx, `
		INSERT INTO crm_journeys (id, name, trigger, template, goal, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,NOW(),NOW())
	`, id, str(in, "name"), str(in, "trigger"), str(in, "template"), str(in, "goal"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": id}, nil
}

func (r *Repository) ListPersonas(ctx context.Context, opts ListOpts) ([]map[string]any, int, error) {
	return r.listGeneric(ctx, "crm_personas", opts, "name, buyer_role, region, seniority, content_tags, story")
}

func (r *Repository) CreatePersona(ctx context.Context, in map[string]any) (map[string]any, error) {
	id := r.NewID()
	_, err := r.db(ctx).Exec(ctx, `
		INSERT INTO crm_personas (id, name, buyer_role, region, seniority, content_tags, story, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,NOW(),NOW())
	`, id, str(in, "name"), str(in, "buyer_role"), str(in, "region"), str(in, "seniority"), tags(in, "content_tags"), str(in, "story"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": id}, nil
}

func (r *Repository) ListEvents(ctx context.Context, opts ListOpts) ([]map[string]any, int, error) {
	return r.listGeneric(ctx, "crm_events", opts, "name, event_type, city, starts_on, ends_on, budget_usd, mql_target, registrations, status")
}

func (r *Repository) CreateEvent(ctx context.Context, in map[string]any) (map[string]any, error) {
	id := r.NewID()
	// starts_on / ends_on are listed and shown but were read by neither create
	// nor PATCH, so an event's dates could never be set.
	var dates [2]any
	for n, k := range []string{"starts_on", "ends_on"} {
		if v, ok := in[k].(string); ok {
			d, err := parseDateField(k, v)
			if err != nil {
				return nil, err
			}
			dates[n] = d
		}
	}
	_, err := r.db(ctx).Exec(ctx, `
		INSERT INTO crm_events (id, name, event_type, city, budget_usd, mql_target, starts_on, ends_on, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,NOW(),NOW())
	`, id, str(in, "name"), str(in, "type"), str(in, "city"), num(in, "budget_usd"), intNum(in, "mql_target"), dates[0], dates[1])
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": id}, nil
}

func (r *Repository) ListContentAssets(ctx context.Context, opts ListOpts) ([]map[string]any, int, error) {
	return r.listGeneric(ctx, "crm_content_assets", opts, "name, asset_type, format, tags, status, usage_count")
}

func (r *Repository) CreateContentAsset(ctx context.Context, in map[string]any) (map[string]any, error) {
	id := r.NewID()
	_, err := r.db(ctx).Exec(ctx, `
		INSERT INTO crm_content_assets (id, name, asset_type, format, tags, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,NOW(),NOW())
	`, id, str(in, "name"), str(in, "type"), str(in, "format"), tags(in, "tags"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": id}, nil
}

func (r *Repository) ListEmailSends(ctx context.Context, opts ListOpts) ([]map[string]any, int, error) {
	return r.listGeneric(ctx, "crm_email_sends", opts, "subject, template, status, scheduled_at, open_rate")
}

func (r *Repository) CreateEmailSend(ctx context.Context, in map[string]any) (map[string]any, error) {
	id := r.NewID()
	status := str(in, "status")
	if status == "" {
		status = "draft"
	}
	_, err := r.db(ctx).Exec(ctx, `
		INSERT INTO crm_email_sends (id, subject, template, body, status, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,NOW(),NOW())
	`, id, str(in, "subject"), str(in, "template"), str(in, "body"), status)
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": id}, nil
}

func (r *Repository) ListSocialPosts(ctx context.Context, opts ListOpts) ([]map[string]any, int, error) {
	items, total, err := r.listGeneric(ctx, "crm_social_posts", opts, "platforms, content, status, scheduled_at")
	if err != nil {
		return nil, 0, err
	}
	for i := range items {
		normalizeSocialAliases(items[i])
	}
	return items, total, nil
}

func (r *Repository) CreateSocialPost(ctx context.Context, in map[string]any) (map[string]any, error) {
	id := r.NewID()
	platforms := str(in, "platforms")
	if platforms == "" {
		network := str(in, "network")
		handle := str(in, "handle")
		switch {
		case network != "" && handle != "":
			platforms = network + " / " + handle
		case network != "":
			platforms = network
		default:
			platforms = handle
		}
	}
	content := str(in, "content")
	if content == "" {
		content = str(in, "message")
	}
	status := str(in, "status")
	if status == "" {
		status = "draft"
	}
	_, err := r.db(ctx).Exec(ctx, `
		INSERT INTO crm_social_posts (id, platforms, content, status, created_at, updated_at)
		VALUES ($1,$2,$3,$4,NOW(),NOW())
	`, id, platforms, content, status)
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": id}, nil
}

func normalizeSocialAliases(row map[string]any) {
	if row == nil {
		return
	}
	platforms, _ := row["platforms"].(string)
	content, _ := row["content"].(string)
	row["network"] = platforms
	row["handle"] = platforms
	row["message"] = content
}

func (r *Repository) GetSocialPost(ctx context.Context, id string) (map[string]any, error) {
	row, err := r.GetGenericRow(ctx, "crm_social_posts", "platforms, content, status, scheduled_at", id)
	if err != nil {
		return nil, err
	}
	normalizeSocialAliases(row)
	return row, nil
}

func (r *Repository) ListSEOKeywords(ctx context.Context, opts ListOpts) ([]map[string]any, int, error) {
	return r.listGeneric(ctx, "crm_seo_keywords", opts, "term, intent, locale, landing_page, rank")
}

func (r *Repository) CreateSEOKeyword(ctx context.Context, in map[string]any) (map[string]any, error) {
	id := r.NewID()
	_, err := r.db(ctx).Exec(ctx, `
		INSERT INTO crm_seo_keywords (id, term, intent, locale, landing_page, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,NOW(),NOW())
	`, id, str(in, "term"), str(in, "intent"), str(in, "locale"), str(in, "landing_page"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": id}, nil
}

func (r *Repository) ListBudgetPlans(ctx context.Context, opts ListOpts) ([]map[string]any, int, error) {
	return r.listGeneric(ctx, "crm_budget_plans", opts, BudgetPlanCols)
}

func (r *Repository) CreateBudgetPlan(ctx context.Context, in map[string]any) (map[string]any, error) {
	if q := str(in, "quarter"); q != "" && !ValidQuarter(q) {
		return nil, invalidField("quarter", "must look like 2027-Q1 or Q1 2027")
	}
	// channels defaults to {} (it used to be stored as JSON null when absent)
	// and must be an object of non-negative numbers, the shape every read sums.
	ch := []byte("{}")
	if raw, ok := in["channels"]; ok && raw != nil {
		v, err := coerceField(PatchField{Key: "channels", Kind: FieldJSONMerge}, raw)
		if err != nil {
			return nil, err
		}
		ch = []byte(v.(string))
	}
	id := r.NewID()
	_, err := r.db(ctx).Exec(ctx, `
		INSERT INTO crm_budget_plans (id, name, quarter, owner, channels, mql_target, sql_target, won_target, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,NOW(),NOW())
	`, id, str(in, "name"), str(in, "quarter"), str(in, "owner"), ch, intNum(in, "mql_target"), intNum(in, "sql_target"), num(in, "won_target"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": id}, nil
}

func (r *Repository) ListMQLs(ctx context.Context, opts ListOpts) ([]map[string]any, int, error) {
	return r.listGeneric(ctx, "crm_mqls", opts, "name, company, score, source, owner, status")
}

func (r *Repository) GetBrandKit(ctx context.Context) (map[string]any, error) {
	row := r.db(ctx).QueryRow(ctx, `SELECT colors, fonts, voice, updated_at FROM crm_brand_kit WHERE id = 'default'`)
	var colors, fonts []byte
	var voice string
	var updated time.Time
	if err := row.Scan(&colors, &fonts, &voice, &updated); err != nil {
		if err == pgx.ErrNoRows {
			return map[string]any{
				"colors": map[string]string{"crm": "#7C3AED", "primary": "#7C3AED"},
				"fonts":  map[string]string{"display": "Fraunces", "body": "DM Sans"},
				"voice":  "Specialty coffee · traceable · partner-first",
			}, nil
		}
		return nil, err
	}
	var c, f map[string]any
	_ = json.Unmarshal(colors, &c)
	_ = json.Unmarshal(fonts, &f)
	return map[string]any{"colors": c, "fonts": f, "voice": voice, "updated_at": updated}, nil
}

func (r *Repository) MarketingHubSummary(ctx context.Context) (map[string]any, error) {
	var campaigns, mqls, assets, events int
	_ = r.db(ctx).QueryRow(ctx, `SELECT COUNT(*)::int FROM crm_campaigns WHERE status = 'live'`).Scan(&campaigns)
	_ = r.db(ctx).QueryRow(ctx, `SELECT COUNT(*)::int FROM crm_mqls`).Scan(&mqls)
	_ = r.db(ctx).QueryRow(ctx, `SELECT COUNT(*)::int FROM crm_content_assets`).Scan(&assets)
	_ = r.db(ctx).QueryRow(ctx, `SELECT COUNT(*)::int FROM crm_events WHERE status IN ('planned','live')`).Scan(&events)

	var plannedBudget, campaignSpend, eventSpend float64
	_ = r.db(ctx).QueryRow(ctx, `
		SELECT COALESCE(SUM(
			COALESCE((channels->>'email')::numeric, 0) +
			COALESCE((channels->>'events')::numeric, 0) +
			COALESCE((channels->>'social')::numeric, 0) +
			COALESCE((channels->>'web')::numeric, 0)
		), 0)
		FROM crm_budget_plans
	`).Scan(&plannedBudget)
	_ = r.db(ctx).QueryRow(ctx, `
		SELECT COALESCE(SUM(budget_usd), 0) FROM crm_campaigns
		WHERE status = 'live' AND budget_usd IS NOT NULL
	`).Scan(&campaignSpend)
	_ = r.db(ctx).QueryRow(ctx, `
		SELECT COALESCE(SUM(budget_usd), 0) FROM crm_events
		WHERE status IN ('planned','live') AND budget_usd IS NOT NULL
	`).Scan(&eventSpend)

	return map[string]any{
		"campaigns_live": campaigns, "mqls_this_month": mqls, "content_assets": assets,
		"budget_burn_pct": budgetBurnPct(plannedBudget, campaignSpend+eventSpend),
		"upcoming_events": events,
	}, nil
}

func (r *Repository) DemandGenMetrics(ctx context.Context) (map[string]any, error) {
	rows, err := r.db(ctx).Query(ctx, `
		SELECT
			CASE
				WHEN LOWER(source) LIKE '%email%' THEN 'Email'
				WHEN LOWER(source) LIKE '%trade%' OR LOWER(source) LIKE '%show%' OR LOWER(source) LIKE '%event%' THEN 'Trade shows'
				WHEN LOWER(source) LIKE '%linkedin%' OR LOWER(source) LIKE '%social%' THEN 'LinkedIn'
				WHEN LOWER(source) LIKE '%web%' OR LOWER(source) LIKE '%seo%' THEN 'Web'
				ELSE 'Other'
			END AS channel,
			COUNT(*)::int AS mqls
		FROM crm_mqls
		GROUP BY 1
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[string]int{}
	for rows.Next() {
		var ch string
		var mqls int
		if err := rows.Scan(&ch, &mqls); err != nil {
			return nil, err
		}
		counts[ch] = mqls
	}
	var emailSends, socialPosts, events int
	_ = r.db(ctx).QueryRow(ctx, `SELECT COUNT(*)::int FROM crm_email_sends WHERE status IN ('sent','queued')`).Scan(&emailSends)
	_ = r.db(ctx).QueryRow(ctx, `SELECT COUNT(*)::int FROM crm_social_posts WHERE LOWER(platforms) LIKE '%linkedin%'`).Scan(&socialPosts)
	_ = r.db(ctx).QueryRow(ctx, `SELECT COUNT(*)::int FROM crm_events WHERE event_type ILIKE '%trade%'`).Scan(&events)

	var budgetSpend float64
	_ = r.db(ctx).QueryRow(ctx, `
		SELECT COALESCE(SUM(
			COALESCE((channels->>'email')::numeric, 0) +
			COALESCE((channels->>'events')::numeric, 0) +
			COALESCE((channels->>'social')::numeric, 0)
		), 0)
		FROM crm_budget_plans
	`).Scan(&budgetSpend)

	channels := []map[string]any{}
	add := func(name string, mqls int, weight float64) {
		if mqls <= 0 {
			return
		}
		cpl := 0.0
		if budgetSpend > 0 && weight > 0 {
			cpl = (budgetSpend * weight) / float64(mqls)
		}
		channels = append(channels, map[string]any{"name": name, "cpl": int(cpl), "mqls": mqls})
	}
	emailMQLs := counts["Email"]
	if emailMQLs == 0 && emailSends > 0 {
		emailMQLs = emailSends
	}
	add("Email", emailMQLs, 0.35)
	tradeMQLs := counts["Trade shows"]
	if tradeMQLs == 0 && events > 0 {
		tradeMQLs = events
	}
	add("Trade shows", tradeMQLs, 0.4)
	linkedInMQLs := counts["LinkedIn"]
	if linkedInMQLs == 0 && socialPosts > 0 {
		linkedInMQLs = socialPosts
	}
	add("LinkedIn", linkedInMQLs, 0.15)
	add("Web", counts["Web"], 0.1)
	if len(channels) == 0 {
		channels = []map[string]any{{"name": "Email", "cpl": 0, "mqls": 0}}
	}
	return map[string]any{"channels": channels, "email_sends": emailSends, "social_posts": socialPosts, "events": events}, nil
}

func str(m map[string]any, k string) string {
	if v, ok := m[k].(string); ok {
		return v
	}
	return ""
}

// tags reads a tag field sent either as the stored comma-separated string or
// as an array of strings; anything else is "".
func tags(m map[string]any, k string) string {
	s, _ := tagsValue(m[k])
	return s
}

func num(m map[string]any, k string) float64 {
	switch v := m[k].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	default:
		return 0
	}
}

func intNum(m map[string]any, k string) int {
	switch v := m[k].(type) {
	case float64:
		return int(v)
	case int:
		return v
	default:
		return 0
	}
}

func (r *Repository) listGeneric(ctx context.Context, table string, opts ListOpts, cols string) ([]map[string]any, int, error) {
	opts.Limit = clampLimit(opts.Limit)
	var total int
	if err := r.db(ctx).QueryRow(ctx, "SELECT COUNT(*)::int FROM "+table).Scan(&total); err != nil {
		return nil, 0, err
	}
	q := fmt.Sprintf(`
		SELECT row_to_json(x)::text FROM (
			SELECT id, %s, created_at, updated_at FROM %s ORDER BY created_at DESC LIMIT $1 OFFSET $2
		) x`, cols, table)
	rows, err := r.db(ctx).Query(ctx, q, opts.Limit, opts.Offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, 0, err
		}
		var row map[string]any
		if err := json.Unmarshal([]byte(raw), &row); err != nil {
			return nil, 0, err
		}
		out = append(out, row)
	}
	return out, total, rows.Err()
}

// BudgetPlanCols is what every budget-plan read returns.
const BudgetPlanCols = "name, quarter, owner, channels, mql_target, sql_target, won_target, published_at, publish_ref"

var budgetPlanFields = []PatchField{
	{Key: "name", Col: "name", Kind: FieldText},
	{Key: "quarter", Col: "quarter", Kind: FieldText},
	{Key: "owner", Col: "owner", Kind: FieldText},
	{Key: "channels", Col: "channels", Kind: FieldJSONMerge},
	{Key: "mql_target", Col: "mql_target", Kind: FieldInt},
	{Key: "sql_target", Col: "sql_target", Kind: FieldInt},
	{Key: "won_target", Col: "won_target", Kind: FieldNumRequired},
}

// budgetPlanFinanceKeys are the fields finance received on publish.
var budgetPlanFinanceKeys = []string{"quarter", "channels", "mql_target", "sql_target", "won_target"}

// PatchBudgetPlan applies a budget-plan edit. PATCH used to accept only
// name/quarter/owner, so a plan's channel amounts and targets were fixed at
// create time. All the create fields are now patchable; channels merges per
// key ({"channels":{"email":5000}} changes email and keeps the rest).
//
// Rule for published plans: once published (published_at set), changing what
// finance received — quarter, channels or targets — is refused with
// ErrConflict unless the body carries "reopen": true. Reopening clears
// published_at/publish_ref so the plan reads as unpublished until it is
// published again; finance keeps the figures it was sent until then. Name and
// owner stay freely editable. Call inside a transaction (the handler does) so
// the lock holds across the check and the update.
func (r *Repository) PatchBudgetPlan(ctx context.Context, id string, patch map[string]any) (map[string]any, error) {
	if raw, ok := patch["quarter"]; ok {
		q, isStr := raw.(string)
		if !isStr || !ValidQuarter(q) {
			return nil, invalidField("quarter", "must look like 2027-Q1 or Q1 2027")
		}
	}
	touchesFinance := false
	for _, k := range budgetPlanFinanceKeys {
		if _, ok := patch[k]; ok {
			touchesFinance = true
			break
		}
	}
	if touchesFinance {
		var publishedAt *time.Time
		if err := r.db(ctx).QueryRow(ctx,
			`SELECT published_at FROM crm_budget_plans WHERE id = $1 FOR UPDATE`, id,
		).Scan(&publishedAt); err != nil {
			return nil, err
		}
		if publishedAt != nil {
			if reopen, _ := patch["reopen"].(bool); !reopen {
				return nil, fmt.Errorf(`%w: plan was published to finance at %s; send "reopen": true to change its quarter, amounts or targets (it must then be published again)`,
					ErrConflict, publishedAt.UTC().Format(time.RFC3339))
			}
			if _, err := r.db(ctx).Exec(ctx,
				`UPDATE crm_budget_plans SET published_at = NULL, publish_ref = NULL WHERE id = $1`, id); err != nil {
				return nil, err
			}
		}
	}
	return r.PatchRow(ctx, "crm_budget_plans", id, patch, budgetPlanFields, BudgetPlanCols)
}

// MarkBudgetPlanPublished records a successful publish on the plan.
func (r *Repository) MarkBudgetPlanPublished(ctx context.Context, id, ref string) error {
	tag, err := r.db(ctx).Exec(ctx,
		`UPDATE crm_budget_plans SET published_at = NOW(), publish_ref = $2, updated_at = NOW() WHERE id = $1`, id, ref)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return nil
}
