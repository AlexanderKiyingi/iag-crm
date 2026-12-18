package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/iag/crm/backend/internal/dmsclient"
	"github.com/iag/crm/backend/internal/models"
)

// SyncedOutlet is the CRM side of one DMS outlet after a sync or an inbound
// dms.outlet.created: the crm_outlets row that now stands for it.
type SyncedOutlet struct {
	ID             string // crm_outlets.id: what DMS stores as crm_ref
	AccountID      string // crm_outlets.account_id; "" while no account is linked
	Inserted       bool   // the CRM row was created by this call
	PendingCreated bool   // a pending import was opened for a rep to be assigned
}

// UpsertOutletFromDMS syncs a DMS outlet into crm_outlets. An outlet already
// copied gets the DMS name, address, channel and score; a new one is inserted
// and opens a pending import.
func (r *Repository) UpsertOutletFromDMS(ctx context.Context, o dmsclient.Outlet) (SyncedOutlet, error) {
	var out SyncedOutlet
	err := r.db(ctx).QueryRow(ctx, `
		UPDATE crm_outlets SET name = $2, city = $3, segment = $4, health = $5, updated_at = NOW()
		WHERE dms_ref = $1
		RETURNING id::text, COALESCE(account_id::text, '')
	`, o.ID, o.Name, o.Address, o.Channel, scoreToHealth(o.Score)).Scan(&out.ID, &out.AccountID)
	if err == nil {
		return out, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}
	return r.insertOutletFromDMS(ctx, o)
}

// EnsureOutletFromDMS makes sure a DMS outlet has a crm_outlets row, without
// touching one that exists. dms.outlet.created carries only an id and a name,
// so an existing row keeps what the last full sync wrote.
func (r *Repository) EnsureOutletFromDMS(ctx context.Context, dmsOutletID, name string) (SyncedOutlet, error) {
	var out SyncedOutlet
	err := r.db(ctx).QueryRow(ctx, `
		SELECT id::text, COALESCE(account_id::text, '') FROM crm_outlets WHERE dms_ref = $1
	`, dmsOutletID).Scan(&out.ID, &out.AccountID)
	if err == nil {
		return out, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}
	return r.insertOutletFromDMS(ctx, dmsclient.Outlet{ID: dmsOutletID, Name: name})
}

// insertOutletFromDMS adds the CRM row and its pending import. dms_ref is
// UNIQUE, so a sync and an inbound event racing on one outlet leave a single
// row: the loser reads the winner's.
func (r *Repository) insertOutletFromDMS(ctx context.Context, o dmsclient.Outlet) (SyncedOutlet, error) {
	var out SyncedOutlet
	name := strings.TrimSpace(o.Name)
	if name == "" {
		name = "DMS outlet"
	}
	err := r.db(ctx).QueryRow(ctx, `
		INSERT INTO crm_outlets (id, name, dms_ref, city, segment, health, owner, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,'',NOW(),NOW())
		ON CONFLICT (dms_ref) DO NOTHING
		RETURNING id::text
	`, r.NewID(), name, o.ID, o.Address, o.Channel, scoreToHealth(o.Score)).Scan(&out.ID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		err = r.db(ctx).QueryRow(ctx, `
			SELECT id::text, COALESCE(account_id::text, '') FROM crm_outlets WHERE dms_ref = $1
		`, o.ID).Scan(&out.ID, &out.AccountID)
		return out, err
	case err != nil:
		return out, err
	}
	out.Inserted = true
	out.PendingCreated, err = r.EnsurePendingImport(ctx, o.ID, name)
	return out, err
}

func scoreToHealth(score string) int {
	switch score {
	case "A", "Gold":
		return 90
	case "B":
		return 75
	case "C":
		return 55
	default:
		return 70
	}
}

// EnsurePendingImport creates a pending import row when missing.
func (r *Repository) EnsurePendingImport(ctx context.Context, dmsOutletID, name string) (bool, error) {
	var exists bool
	_ = r.db(ctx).QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM crm_bridge_pending_imports WHERE dms_outlet_id = $1)`, dmsOutletID).Scan(&exists)
	if exists {
		return false, nil
	}
	id := r.NewID()
	_, err := r.db(ctx).Exec(ctx, `
		INSERT INTO crm_bridge_pending_imports (id, dms_outlet_id, channel, beat, status, created_at)
		VALUES ($1,$2,'DMS','auto','pending',NOW())
	`, id, dmsOutletID)
	return true, err
}

func (r *Repository) TouchBridgeStreams(ctx context.Context) error {
	_, err := r.db(ctx).Exec(ctx, `UPDATE crm_bridge_streams SET last_sync_at = NOW(), record_count = record_count + 1`)
	return err
}

func (r *Repository) SetDealFinanceARRef(ctx context.Context, dealID, ref string) error {
	_, err := r.db(ctx).Exec(ctx, `UPDATE crm_deals SET finance_ar_ref = $2, updated_at = NOW() WHERE id = $1`, dealID, ref)
	return err
}

func (r *Repository) SetQuoteFinanceARRef(ctx context.Context, quoteID, ref string) error {
	_, err := r.db(ctx).Exec(ctx, `UPDATE crm_quotes SET finance_ar_ref = $2, updated_at = NOW() WHERE id = $1`, quoteID, ref)
	return err
}

func (r *Repository) SetQuoteContractRef(ctx context.Context, quoteID, contractNo string) error {
	_, err := r.db(ctx).Exec(ctx, `UPDATE crm_quotes SET contract_ref = $2, updated_at = NOW() WHERE id = $1 OR ref = $1`, quoteID, contractNo)
	return err
}

func (r *Repository) DeleteDeal(ctx context.Context, id string) error {
	// Unpaid commission accruals are reversed with the deal; paid ones survive
	// it (crm_commissions.deal_id is ON DELETE SET NULL, the row keeps its
	// snapshot).
	return r.WithinTx(ctx, func(ctx context.Context) error {
		if err := r.reverseDealCommissions(ctx, id, "deal deleted"); err != nil {
			return err
		}
		tag, err := r.db(ctx).Exec(ctx, `DELETE FROM crm_deals WHERE id = $1`, id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return pgx.ErrNoRows
		}
		return nil
	})
}

func (r *Repository) DeleteLead(ctx context.Context, id string) error {
	tag, err := r.db(ctx).Exec(ctx, `DELETE FROM crm_leads WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return nil
}

func (r *Repository) DeleteQuote(ctx context.Context, id string) error {
	tag, err := r.db(ctx).Exec(ctx, `DELETE FROM crm_quotes WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return nil
}

func (r *Repository) DeleteTicket(ctx context.Context, id string) error {
	tag, err := r.db(ctx).Exec(ctx, `DELETE FROM crm_tickets WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return nil
}

func (r *Repository) DeleteCampaign(ctx context.Context, id string) error {
	tag, err := r.db(ctx).Exec(ctx, `DELETE FROM crm_campaigns WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return nil
}

func (r *Repository) PatchActivity(ctx context.Context, id string, patch map[string]any) (models.Activity, error) {
	if !isUUID(id) {
		return models.Activity{}, pgx.ErrNoRows
	}
	sets := []string{}
	args := []any{id}
	i := 2
	for _, field := range []struct{ key, col string }{
		{"subject", "subject"}, {"body", "body"}, {"type", "activity_type"}, {"owner", "owner"},
		// status was not a column at all, so a follow-up could never be marked
		// Done — it stayed Planned for ever no matter what the operator clicked.
		{"status", "status"},
		// outlet_ref was create-only.
		{"outlet_ref", "outlet_ref"},
	} {
		v, ok := patch[field.key]
		if !ok {
			continue
		}
		// These are text columns, all NOT NULL but outlet_ref: a JSON null
		// clears to "" rather than failing the update, a number is refused,
		// and subject stays required as it is on create.
		s, isStr := v.(string)
		if v != nil && !isStr {
			return models.Activity{}, fmt.Errorf("%w: %s must be a string", ErrInvalidInput, field.key)
		}
		if field.key == "subject" && strings.TrimSpace(s) == "" {
			return models.Activity{}, fmt.Errorf("%w: subject is required", ErrInvalidInput)
		}
		sets = append(sets, fmt.Sprintf("%s = $%d", field.col, i))
		if field.key == "outlet_ref" {
			args = append(args, nullStr(s))
		} else {
			args = append(args, s)
		}
		i++
	}
	if v, ok := patch["occurred_at"]; ok {
		// occurred_at is NOT NULL: a blank or unreadable value cannot clear it,
		// it used to reach the column as NULL and fail the update with a 500.
		t := parsePatchTime(v)
		if t == nil {
			return models.Activity{}, fmt.Errorf("%w: occurred_at must be a date or date-time", ErrInvalidInput)
		}
		sets = append(sets, fmt.Sprintf("occurred_at = $%d", i))
		args = append(args, t)
		i++
	}
	if v, ok := patch["due_at"]; ok {
		// due_at was missing from the original schema; blank clears it.
		sets = append(sets, fmt.Sprintf("due_at = $%d", i))
		args = append(args, parsePatchTime(v))
		i++
	}
	if attrs, ok := patchAttrs(patch); ok {
		sets = append(sets, attrs.SetExpr(i))
		args = append(args, attrs.Arg())
		i++
	}
	// The customer an activity is about was not patchable at all: CreateActivity
	// resolves `account` to a name and an id, and PatchActivity carried neither,
	// so re-pointing a follow-up at a different customer returned 200 and changed
	// nothing. Both move together, for the reason PatchDeal spells out — a name
	// and an account_id that disagree read as correct and join as wrong.
	// account_id is accepted too, as on create; it wins over a name, and the
	// name is read from the account when the body does not carry one.
	if accountID, ok := patch["account_id"].(string); ok && strings.TrimSpace(accountID) != "" {
		accountID = strings.TrimSpace(accountID)
		name, _ := patch["account"].(string)
		if !isUUID(accountID) {
			return models.Activity{}, fmt.Errorf("%w: unknown account_id", ErrInvalidInput)
		}
		var stored string
		err := r.db(ctx).QueryRow(ctx, `SELECT name FROM crm_accounts WHERE id = $1`, accountID).Scan(&stored)
		if errors.Is(err, pgx.ErrNoRows) {
			return models.Activity{}, fmt.Errorf("%w: unknown account_id", ErrInvalidInput)
		}
		if err != nil {
			return models.Activity{}, err
		}
		if strings.TrimSpace(name) == "" {
			name = stored
		}
		sets = append(sets, fmt.Sprintf("account_name = $%d", i), fmt.Sprintf("account_id = $%d", i+1))
		args = append(args, name, accountID)
		i += 2
	} else if v, ok := patch["account"].(string); ok {
		accountID, err := r.resolveAccountID(ctx, v)
		if err != nil {
			return models.Activity{}, err
		}
		sets = append(sets, fmt.Sprintf("account_name = $%d", i))
		args = append(args, v)
		i++
		sets = append(sets, fmt.Sprintf("account_id = $%d", i))
		args = append(args, nullStr(accountID))
		i++
	} else if _, ok := patch["account_id"]; ok {
		// account_id "" or null with no name: detach the customer.
		sets = append(sets, fmt.Sprintf("account_name = $%d", i), fmt.Sprintf("account_id = $%d", i+1))
		args = append(args, "", nil)
		i += 2
	}
	var err error
	if i, err = r.patchLinks(ctx, patch, &sets, &args, i); err != nil {
		return models.Activity{}, err
	}
	if len(sets) == 0 {
		return r.GetActivity(ctx, id)
	}
	q := fmt.Sprintf("UPDATE crm_activities SET %s WHERE id = $1", stringsJoin(sets, ", "))
	tag, err := r.db(ctx).Exec(ctx, q, args...)
	if err != nil {
		return models.Activity{}, err
	}
	if tag.RowsAffected() == 0 {
		return models.Activity{}, pgx.ErrNoRows
	}
	return r.GetActivity(ctx, id)
}

func (r *Repository) DeleteActivity(ctx context.Context, id string) error {
	tag, err := r.db(ctx).Exec(ctx, `DELETE FROM crm_activities WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return nil
}

func (r *Repository) GetActivity(ctx context.Context, id string) (models.Activity, error) {
	row := r.db(ctx).QueryRow(ctx, `
		SELECT id, activity_type, subject, body, account_id, account_name, contact_id, deal_id,
		       outlet_ref, owner, occurred_at, due_at, status, attrs, created_at
		FROM crm_activities WHERE id = $1
	`, id)
	a, err := scanActivity(row)
	if err != nil {
		return a, err
	}
	one := []models.Activity{a}
	r.fillActivityLinks(ctx, one)
	return one[0], nil
}

func stringsJoin(parts []string, sep string) string {
	if len(parts) == 0 {
		return ""
	}
	out := parts[0]
	for i := 1; i < len(parts); i++ {
		out += sep + parts[i]
	}
	return out
}

// splitCSV splits a comma-separated value into trimmed, non-empty parts.
func splitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	raw := strings.Split(s, ",")
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// GlobalSearch finds entities matching q across core CRM tables. scope, when
// set, confines every table to that owner's rows — the same boundary the list
// endpoints enforce; search used to return every rep's records.
func (r *Repository) GlobalSearch(ctx context.Context, q string, limit int, scope string) ([]map[string]any, error) {
	if limit <= 0 {
		limit = 25
	}
	pattern := "%" + q + "%"
	rows, err := r.db(ctx).Query(ctx, `
		SELECT kind, id, label, extra FROM (
			SELECT 'account' AS kind, id, name AS label, segment AS extra FROM crm_accounts WHERE (name ILIKE $1 OR segment ILIKE $1) AND ($3 = '' OR owner = $3)
			UNION ALL
			SELECT 'contact', id, name, email FROM crm_contacts WHERE (name ILIKE $1 OR email ILIKE $1) AND ($3 = '' OR owner = $3)
			UNION ALL
			SELECT 'deal', id, name, account_name FROM crm_deals WHERE (name ILIKE $1 OR account_name ILIKE $1 OR ref ILIKE $1) AND ($3 = '' OR owner = $3)
			UNION ALL
			SELECT 'lead', id, name, company FROM crm_leads WHERE (name ILIKE $1 OR company ILIKE $1 OR ref ILIKE $1) AND ($3 = '' OR owner = $3)
			UNION ALL
			SELECT 'quote', id, ref, account_name FROM crm_quotes WHERE (ref ILIKE $1 OR account_name ILIKE $1) AND ($3 = '' OR owner = $3)
		) hits ORDER BY label LIMIT $2
	`, pattern, limit, scope)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var kind, id, label, extra string
		if err := rows.Scan(&kind, &id, &label, &extra); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"kind": kind, "id": id, "label": label, "extra": extra})
	}
	return out, rows.Err()
}

// SEOAuditStaleAfter is how long a job may stay `running` before it is
// reported as failed. An audit is bounded well below this (page fetch 10 s,
// robots/sitemap 5 s each), so a job still running past it was orphaned —
// the process restarted mid-audit — and will never finish.
const SEOAuditStaleAfter = 2 * time.Minute

func (r *Repository) CreateSEOAuditJob(ctx context.Context, id, url, keyword string) error {
	_, err := r.db(ctx).Exec(ctx, `
		INSERT INTO crm_seo_audit_jobs (id, url, keyword, status, created_at) VALUES ($1,$2,$3,'running',NOW())
	`, id, url, keyword)
	return err
}

// CompleteSEOAuditJob stores a finished audit: its score, the findings list
// (kept as its own column for existing readers) and the full report.
func (r *Repository) CompleteSEOAuditJob(ctx context.Context, id string, score int, findings, report any) error {
	rawFindings, err := json.Marshal(findings)
	if err != nil {
		return err
	}
	rawReport, err := json.Marshal(report)
	if err != nil {
		return err
	}
	_, err = r.db(ctx).Exec(ctx, `
		UPDATE crm_seo_audit_jobs
		   SET status = 'completed', score = $2, findings = $3::jsonb, report = $4::jsonb, error = NULL, completed_at = NOW()
		 WHERE id = $1
	`, id, score, rawFindings, rawReport)
	return err
}

// FailSEOAuditJob ends a job that could not audit the page. message is shown
// to the user; there is deliberately no score.
func (r *Repository) FailSEOAuditJob(ctx context.Context, id, message string) error {
	_, err := r.db(ctx).Exec(ctx, `
		UPDATE crm_seo_audit_jobs SET status = 'failed', error = $2, score = NULL, completed_at = NOW()
		 WHERE id = $1
	`, id, message)
	return err
}

func (r *Repository) GetSEOAuditJob(ctx context.Context, id string) (map[string]any, error) {
	row := r.db(ctx).QueryRow(ctx, `
		SELECT id::text, url, keyword, status, score, findings, report, error, created_at, completed_at,
		       (status = 'running' AND created_at < NOW() - make_interval(secs => $2))
		  FROM crm_seo_audit_jobs WHERE id::text = $1
	`, id, SEOAuditStaleAfter.Seconds())
	var jobID, url, keyword, status string
	var score *int
	var findings, report []byte
	var errMsg *string
	var created time.Time
	var completed *time.Time
	var stale bool
	if err := row.Scan(&jobID, &url, &keyword, &status, &score, &findings, &report, &errMsg, &created, &completed, &stale); err != nil {
		return nil, err
	}
	out := map[string]any{
		"id": jobID, "url": url, "status": status, "created_at": created, "completed_at": completed,
	}
	if keyword != "" {
		out["keyword"] = keyword
	}
	if stale {
		out["status"] = "failed"
		msg := "the audit did not finish (the service restarted while it ran); run it again"
		errMsg = &msg
	}
	if errMsg != nil {
		out["error"] = *errMsg
	}
	if score != nil {
		out["score"] = *score
	}
	var parsed any
	if json.Unmarshal(findings, &parsed) == nil && parsed != nil {
		out["findings"] = parsed
	}
	var rep any
	if json.Unmarshal(report, &rep) == nil && rep != nil {
		out["report"] = rep
	}
	return out, nil
}

// SEOKeywordTarget returns a keyword row's term and landing page, so an audit
// can be run for a keyword without the caller repeating them.
func (r *Repository) SEOKeywordTarget(ctx context.Context, id string) (term, landingPage string, err error) {
	err = r.db(ctx).QueryRow(ctx, `
		SELECT term, landing_page FROM crm_seo_keywords WHERE id::text = $1
	`, id).Scan(&term, &landingPage)
	return term, landingPage, err
}

// LiveNotifications builds notifications from recent CRM activity.
// scope, when set, applies the activity boundary (own activities, or on an
// account the caller owns) so a rep's bell does not show other reps' activity
// subjects.
func (r *Repository) LiveNotifications(ctx context.Context, limit int, scope string) ([]models.Notification, error) {
	if limit <= 0 {
		limit = 9
	}
	rows, err := r.db(ctx).Query(ctx, `
		SELECT activity_type, subject, owner, occurred_at FROM crm_activities
		WHERE $2 = '' OR owner = $2 OR account_id IN (SELECT id FROM crm_accounts WHERE owner = $2)
		ORDER BY occurred_at DESC LIMIT $1
	`, limit, scope)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []models.Notification{}
	for rows.Next() {
		var kind, subject, owner string
		var at time.Time
		if err := rows.Scan(&kind, &subject, &owner, &at); err != nil {
			return nil, err
		}
		out = append(out, models.Notification{
			Kind: "crm", Icon: "•", Title: subject, Body: owner, Time: relativeTouch(at), Go: "activities",
		})
	}
	return out, nil
}

// ComputeOverviewMetrics derives dashboard metrics from live data.
func (r *Repository) ComputeOverviewMetrics(ctx context.Context, rangeKey string) (models.RangeMetrics, error) {
	summary, err := r.PipelineSummary(ctx, "")
	if err != nil {
		return models.RangeMetrics{}, err
	}
	var outlets int
	_ = r.db(ctx).QueryRow(ctx, `SELECT COUNT(*)::int FROM crm_outlets`).Scan(&outlets)
	weighted, _ := summary["pipeline_weighted"].(float64)
	winRate, _ := summary["win_rate"].(float64)
	velocity, _ := summary["velocity_days"].(int)
	if rangeKey == "" {
		rangeKey = "week"
	}
	metrics := models.RangeMetrics{
		Label: overviewRangeLabel(rangeKey), Pipeline: fmt.Sprintf("$%.0fK", weighted/1000), PipelineDelta: "live",
		Outlets: fmt.Sprintf("%d", outlets), WinRate: fmt.Sprintf("%.1f", winRate),
		Cycle: fmt.Sprintf("%d", velocity), NRR: "—",
	}
	series, labels, err := r.pipelineSeries(ctx, rangeKey)
	if err == nil {
		metrics = mergeOverviewMetrics(metrics, series, labels)
	} else {
		// The headline figures above are real. A fabricated series was grafted on
		// here when pipelineSeries failed, which left invented movement sitting
		// beside live totals in one payload with nothing to tell them apart. The
		// series is now left empty and the client simply renders no chart.
		metrics.Series = []int{}
		metrics.XLabels = []string{}
	}
	return metrics, nil
}

// LiveBridgeStatus returns bridge status from database counts.
func (r *Repository) LiveBridgeStatus(ctx context.Context) map[string]any {
	var bridged, streams, pending int
	var lastSync *time.Time
	_ = r.db(ctx).QueryRow(ctx, `SELECT COUNT(*)::int FROM crm_accounts WHERE dms_bridged = TRUE`).Scan(&bridged)
	_ = r.db(ctx).QueryRow(ctx, `SELECT COUNT(*)::int FROM crm_bridge_streams`).Scan(&streams)
	_ = r.db(ctx).QueryRow(ctx, `SELECT COUNT(*)::int FROM crm_bridge_pending_imports WHERE status = 'pending'`).Scan(&pending)
	_ = r.db(ctx).QueryRow(ctx, `SELECT MAX(last_sync_at) FROM crm_bridge_streams`).Scan(&lastSync)
	last := "never"
	if lastSync != nil {
		last = relativeTouch(*lastSync)
	}
	return map[string]any{
		"connected":        streams > 0,
		"streams":          streams,
		"accounts_bridged": bridged,
		"last_sync_at":     last,
		"pending_imports":  pending,
	}
}
