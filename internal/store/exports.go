package store

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Export jobs build a real file from the caller's owner-scoped records and
// store it in crm_export_files (0025). See db/migrations/0025_export_files.sql.

// MaxExportBytes is the largest file the generator will store. Past it the job
// fails with a message asking for a shorter range; the table's CHECK (25 MiB)
// is only a backstop.
const MaxExportBytes = 20 << 20

// ExportFileTTL is how long a generated file is kept before it is purged.
const ExportFileTTL = 7 * 24 * time.Hour

// ErrExportTooLarge is returned when the generated file would exceed MaxExportBytes.
var ErrExportTooLarge = errors.New("export too large")

// exportColumn is one CSV column: its header and the SQL expression that
// yields it. ts marks timestamps, rendered as RFC 3339 UTC.
type exportColumn struct {
	header string
	expr   string
	ts     bool
	date   bool
}

// exportEntity describes one exportable table. scope is the owner rule the
// matching list endpoint applies: "owner" (owner = caller) or "activity"
// (owned by the caller, or on an account the caller owns — applyActivityScope).
type exportEntity struct {
	name    string
	table   string
	timeCol string
	scope   string
	columns []exportColumn
}

// Exports carry no database ids: people read them, and an id means nothing
// outside the app (nothing re-imports these files). Links to another record
// are written as that record's number or name. The row being exported is
// aliased "t" so these lookups can name its link column unambiguously.
const (
	// exportDealLabel is the linked deal's number, or its name when it has none.
	exportDealLabel = `(SELECT COALESCE(NULLIF(d.ref, ''), d.name) FROM crm_deals d WHERE d.id = t.deal_id)`
	// exportContactName is the linked contact's name.
	exportContactName = `(SELECT c.name FROM crm_contacts c WHERE c.id = t.contact_id)`
)

var exportEntities = map[string]exportEntity{
	"deals": {name: "deals", table: "crm_deals", timeCol: "updated_at", scope: "owner", columns: []exportColumn{
		{header: "ref", expr: "ref"}, {header: "name", expr: "name"}, {header: "account", expr: "account_name"},
		{header: "stage", expr: "stage"},
		{header: "probability", expr: "probability"}, {header: "owner", expr: "owner"},
		{header: "currency", expr: "currency"}, {header: "amount", expr: "amount"},
		{header: "close_date", expr: "close_date", date: true}, {header: "source", expr: "source"},
		{header: "won_at", expr: "won_at", ts: true}, {header: "lost_at", expr: "lost_at", ts: true},
		{header: "created_at", expr: "created_at", ts: true}, {header: "updated_at", expr: "updated_at", ts: true},
	}},
	"accounts": {name: "accounts", table: "crm_accounts", timeCol: "updated_at", scope: "owner", columns: []exportColumn{
		{header: "name", expr: "name"}, {header: "type", expr: "account_type"},
		{header: "country", expr: "country"}, {header: "segment", expr: "segment"}, {header: "owner", expr: "owner"},
		{header: "status", expr: "status"}, {header: "health_score", expr: "health_score"},
		{header: "email", expr: "email"}, {header: "phone", expr: "phone"},
		{header: "last_touch_at", expr: "last_touch_at", ts: true},
		{header: "created_at", expr: "created_at", ts: true}, {header: "updated_at", expr: "updated_at", ts: true},
	}},
	"contacts": {name: "contacts", table: "crm_contacts", timeCol: "updated_at", scope: "owner", columns: []exportColumn{
		{header: "name", expr: "name"}, {header: "account", expr: "account_name"},
		{header: "title", expr: "title"}, {header: "email", expr: "email"},
		{header: "phone", expr: "phone"}, {header: "buyer_role", expr: "buyer_role"}, {header: "owner", expr: "owner"},
		{header: "is_primary", expr: "is_primary"}, {header: "status", expr: "status"},
		{header: "created_at", expr: "created_at", ts: true}, {header: "updated_at", expr: "updated_at", ts: true},
	}},
	"leads": {name: "leads", table: "crm_leads", timeCol: "updated_at", scope: "owner", columns: []exportColumn{
		{header: "ref", expr: "ref"}, {header: "name", expr: "name"}, {header: "company", expr: "company"},
		{header: "email", expr: "email"}, {header: "phone", expr: "phone"}, {header: "source", expr: "source"},
		{header: "segment", expr: "segment"}, {header: "region", expr: "region"}, {header: "score", expr: "score"},
		{header: "status", expr: "status"}, {header: "owner", expr: "owner"},
		{header: "created_at", expr: "created_at", ts: true}, {header: "updated_at", expr: "updated_at", ts: true},
	}},
	"activities": {name: "activities", table: "crm_activities", timeCol: "occurred_at", scope: "activity", columns: []exportColumn{
		{header: "type", expr: "activity_type"}, {header: "subject", expr: "subject"},
		{header: "account", expr: "account_name"},
		{header: "deal", expr: exportDealLabel}, {header: "contact", expr: exportContactName},
		{header: "owner", expr: "owner"}, {header: "status", expr: "status"},
		{header: "occurred_at", expr: "occurred_at", ts: true}, {header: "due_at", expr: "due_at", ts: true},
	}},
	"quotes": {name: "quotes", table: "crm_quotes", timeCol: "updated_at", scope: "owner", columns: []exportColumn{
		{header: "ref", expr: "ref"}, {header: "account", expr: "account_name"},
		{header: "deal", expr: exportDealLabel}, {header: "currency", expr: "currency"}, {header: "total", expr: "total"},
		{header: "status", expr: "status"}, {header: "valid_until", expr: "valid_until", date: true},
		{header: "owner", expr: "owner"},
		{header: "created_at", expr: "created_at", ts: true}, {header: "updated_at", expr: "updated_at", ts: true},
	}},
	"tickets": {name: "tickets", table: "crm_tickets", timeCol: "updated_at", scope: "owner", columns: []exportColumn{
		{header: "ref", expr: "ref"}, {header: "subject", expr: "subject"}, {header: "account", expr: "account_name"},
		{header: "priority", expr: "priority"}, {header: "status", expr: "status"}, {header: "channel", expr: "channel"},
		{header: "owner", expr: "owner"}, {header: "sla_due_at", expr: "sla_due_at", ts: true},
		{header: "created_at", expr: "created_at", ts: true}, {header: "updated_at", expr: "updated_at", ts: true},
	}},
}

// exportPages maps a page name (POST /exports/views/:page) to what it exports.
// "forecasts" exports open deals expected to close in the range rather than
// deals touched in it — that is what the forecast page shows.
var exportPages = map[string][]string{
	"dashboard":  {"deals", "accounts", "leads", "activities"},
	"overview":   {"deals", "accounts", "leads", "activities"},
	"forecasts":  {"deals"},
	"forecast":   {"deals"},
	"pipeline":   {"deals"},
	"deals":      {"deals"},
	"accounts":   {"accounts"},
	"contacts":   {"contacts"},
	"leads":      {"leads"},
	"activities": {"activities"},
	"quotes":     {"quotes"},
	"tickets":    {"tickets"},
}

// ExportRanges are the accepted range keys. Each is a calendar period that
// started at date_trunc(range, NOW()) (UTC); "all" applies no window.
var ExportRanges = []string{"week", "month", "quarter", "year", "all"}

// exportRangeSpan is the length of each calendar range, for windows that
// look forward (the forecast page's close dates).
var exportRangeSpan = map[string]string{"week": "7 days", "month": "1 month", "quarter": "3 months", "year": "1 year"}

// ExportPages lists the accepted page names, sorted.
func ExportPages() []string {
	out := make([]string, 0, len(exportPages))
	for k := range exportPages {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ExportPageEntities returns what a page exports, or nil for an unknown page.
func ExportPageEntities(page string) []string {
	return exportPages[strings.ToLower(strings.TrimSpace(page))]
}

// ValidExportRange reports whether key is an accepted range.
func ValidExportRange(key string) bool {
	for _, r := range ExportRanges {
		if r == key {
			return true
		}
	}
	return false
}

// ExportRequest is what one job generates.
type ExportRequest struct {
	JobID       string
	Page        string
	Range       string
	RequestedBy string
	// ScopeOwner is the caller's enforced owner scope ("" = unrestricted),
	// exactly as scopedListOpts sets it for the list endpoints.
	ScopeOwner string
}

// ExportFile is a generated file.
type ExportFile struct {
	Filename    string
	ContentType string
	Content     []byte
	RowCounts   map[string]int
}

// CreateExportJob records a queued job for the requester.
func (r *Repository) CreateExportJob(ctx context.Context, id, page, rangeKey, formats, requestedBy string) error {
	_, err := r.db(ctx).Exec(ctx, `
		INSERT INTO crm_export_jobs (id, page, range_key, formats, status, requested_by, created_at)
		VALUES ($1,$2,$3,$4,'running',$5,NOW())
	`, id, page, rangeKey, formats, requestedBy)
	return err
}

// RunExportJob generates the file for a job already created with
// CreateExportJob, stores it, and marks the job completed — or failed, with
// the reason, when generation fails. The returned error is the generation
// error (already recorded on the job).
func (r *Repository) RunExportJob(ctx context.Context, req ExportRequest) error {
	// Old files are purged on the way in; there is no other sweeper.
	_, _ = r.db(ctx).Exec(ctx, `DELETE FROM crm_export_files WHERE created_at < NOW() - make_interval(secs => $1)`,
		ExportFileTTL.Seconds())

	file, genErr := r.GenerateExport(ctx, req)
	if genErr == nil {
		genErr = r.storeExport(ctx, req.JobID, file)
	}
	if genErr != nil {
		msg := "the export could not be generated"
		if errors.Is(genErr, ErrExportTooLarge) {
			msg = fmt.Sprintf("the export is larger than %d MiB; choose a shorter range", MaxExportBytes>>20)
		}
		_, _ = r.db(context.WithoutCancel(ctx)).Exec(context.WithoutCancel(ctx), `
			UPDATE crm_export_jobs SET status = 'failed', error = $2, completed_at = NOW() WHERE id::text = $1
		`, req.JobID, msg)
		return genErr
	}
	return nil
}

func (r *Repository) storeExport(ctx context.Context, jobID string, f ExportFile) error {
	counts, _ := json.Marshal(f.RowCounts)
	return r.WithinTx(ctx, func(ctx context.Context) error {
		if _, err := r.db(ctx).Exec(ctx, `
			INSERT INTO crm_export_files (job_id, filename, content_type, size_bytes, content, created_at)
			VALUES ($1::uuid, $2, $3, $4, $5, NOW())
			ON CONFLICT (job_id) DO UPDATE SET filename = EXCLUDED.filename, content_type = EXCLUDED.content_type,
				size_bytes = EXCLUDED.size_bytes, content = EXCLUDED.content, created_at = EXCLUDED.created_at
		`, jobID, f.Filename, f.ContentType, len(f.Content), f.Content); err != nil {
			return err
		}
		_, err := r.db(ctx).Exec(ctx, `
			UPDATE crm_export_jobs
			   SET status = 'completed', error = NULL, row_counts = $2::jsonb, completed_at = NOW(),
			       result_url = '/v1/exports/jobs/' || id::text || '/download'
			 WHERE id::text = $1
		`, jobID, counts)
		return err
	})
}

// GenerateExport builds the CSV (one entity) or zip of CSVs (several) for a
// page and range, confined to req.ScopeOwner.
func (r *Repository) GenerateExport(ctx context.Context, req ExportRequest) (ExportFile, error) {
	entities := ExportPageEntities(req.Page)
	if entities == nil {
		return ExportFile{}, fmt.Errorf("%w: unknown export page %q", ErrInvalidInput, req.Page)
	}
	if !ValidExportRange(req.Range) {
		return ExportFile{}, fmt.Errorf("%w: unknown export range %q", ErrInvalidInput, req.Range)
	}
	page := strings.ToLower(strings.TrimSpace(req.Page))
	forecast := page == "forecasts" || page == "forecast"
	stamp := time.Now().UTC().Format("20060102")
	base := fmt.Sprintf("crm-%s-%s-%s", sanitizeFilePart(page), req.Range, stamp)

	counts := map[string]int{}
	csvs := make([][]byte, 0, len(entities))
	total := 0
	for _, name := range entities {
		data, n, err := r.exportEntityCSV(ctx, exportEntities[name], req.Range, req.ScopeOwner, forecast, MaxExportBytes-total)
		if err != nil {
			return ExportFile{}, err
		}
		counts[name] = n
		total += len(data)
		csvs = append(csvs, data)
	}
	if len(entities) == 1 {
		return ExportFile{Filename: base + ".csv", ContentType: "text/csv; charset=utf-8", Content: csvs[0], RowCounts: counts}, nil
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for i, name := range entities {
		w, err := zw.Create(name + ".csv")
		if err != nil {
			return ExportFile{}, err
		}
		if _, err := w.Write(csvs[i]); err != nil {
			return ExportFile{}, err
		}
	}
	if err := zw.Close(); err != nil {
		return ExportFile{}, err
	}
	if buf.Len() > MaxExportBytes {
		return ExportFile{}, ErrExportTooLarge
	}
	return ExportFile{Filename: base + ".zip", ContentType: "application/zip", Content: buf.Bytes(), RowCounts: counts}, nil
}

func (r *Repository) exportEntityCSV(ctx context.Context, e exportEntity, rangeKey, scope string, forecast bool, budget int) ([]byte, int, error) {
	cols := make([]string, len(e.columns))
	headers := make([]string, len(e.columns))
	for i, c := range e.columns {
		headers[i] = c.header
		switch {
		case c.ts:
			cols[i] = fmt.Sprintf(`COALESCE(to_char(%s AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'), '')`, c.expr)
		case c.date:
			cols[i] = fmt.Sprintf(`COALESCE(to_char(%s, 'YYYY-MM-DD'), '')`, c.expr)
		default:
			cols[i] = fmt.Sprintf(`COALESCE(%s::text, '')`, c.expr)
		}
	}
	where := []string{"1=1"}
	args := []any{}
	i := 1
	opts := ListOpts{ScopeOwner: scope}
	if e.scope == "activity" {
		where, args = applyActivityScope(opts, where, args, &i)
	} else {
		where, args = applyScope(opts, "owner", where, args, &i)
	}
	if forecast && e.name == "deals" {
		where = append(where, "stage NOT IN ('won','lost')")
		if rangeKey != "all" {
			where = append(where, fmt.Sprintf(
				"close_date >= date_trunc($%d, NOW())::date AND close_date < (date_trunc($%d, NOW()) + $%d::interval)::date", i, i, i+1))
			args = append(args, rangeKey, exportRangeSpan[rangeKey])
			i += 2
		}
	} else if rangeKey != "all" {
		where = append(where, fmt.Sprintf("%s >= date_trunc($%d, NOW())", e.timeCol, i))
		args = append(args, rangeKey)
		i++
	}
	rows, err := r.db(ctx).Query(ctx, "SELECT "+strings.Join(cols, ", ")+" FROM "+e.table+" t"+
		" WHERE "+strings.Join(where, " AND ")+" ORDER BY "+e.timeCol+" DESC, id", args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	if err := w.Write(headers); err != nil {
		return nil, 0, err
	}
	n := 0
	vals := make([]string, len(cols))
	ptrs := make([]any, len(cols))
	for k := range vals {
		ptrs[k] = &vals[k]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return nil, 0, err
		}
		rec := make([]string, len(vals))
		for k, v := range vals {
			rec[k] = csvSafe(blankUUID(v))
		}
		if err := w.Write(rec); err != nil {
			return nil, 0, err
		}
		n++
		if n%500 == 0 {
			w.Flush()
			if buf.Len() > budget {
				return nil, 0, ErrExportTooLarge
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, 0, err
	}
	if buf.Len() > budget {
		return nil, 0, ErrExportTooLarge
	}
	return buf.Bytes(), n, nil
}

// uuidCell matches a cell that is nothing but a uuid.
var uuidCell = regexp.MustCompile(`^(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// blankUUID empties a cell that holds a bare uuid. No export column is an id
// any more, but a few text columns once took one (quotes created before
// QT- numbering used their own uuid as ref), and an export must never
// show a database id.
func blankUUID(v string) string {
	if uuidCell.MatchString(strings.TrimSpace(v)) {
		return ""
	}
	return v
}

// csvSafe defuses spreadsheet formula injection: a cell a spreadsheet would
// evaluate (=, +, -, @, tab, CR) is prefixed with an apostrophe. Plain
// negative numbers are left alone so amounts stay numeric.
func csvSafe(v string) string {
	if v == "" {
		return v
	}
	switch v[0] {
	case '=', '+', '@', '\t', '\r':
		return "'" + v
	case '-':
		if isNumeric(v) {
			return v
		}
		return "'" + v
	}
	return v
}

func isNumeric(v string) bool {
	if len(v) < 2 {
		return false
	}
	dot := false
	for _, ch := range v[1:] {
		switch {
		case ch >= '0' && ch <= '9':
		case ch == '.' && !dot:
			dot = true
		default:
			return false
		}
	}
	return true
}

func sanitizeFilePart(s string) string {
	var b strings.Builder
	for _, ch := range strings.ToLower(s) {
		if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-' {
			b.WriteRune(ch)
		}
	}
	if b.Len() == 0 {
		return "export"
	}
	return b.String()
}

// ExportJob is a job as GET /exports/jobs/:id reports it.
type ExportJob struct {
	ID          string
	Page        string
	Range       string
	Formats     string
	Status      string
	ResultURL   string
	Error       string
	RequestedBy string
	RowCounts   map[string]int
	Filename    string
	SizeBytes   int
	HasFile     bool
	CreatedAt   time.Time
	CompletedAt *time.Time
}

// Map renders the job for the API. requested_by is not exposed.
func (j ExportJob) Map() map[string]any {
	out := map[string]any{
		"id": j.ID, "page": j.Page, "range": j.Range, "formats": j.Formats,
		"status": j.Status, "result_url": j.ResultURL, "created_at": j.CreatedAt, "completed_at": j.CompletedAt,
	}
	if j.Error != "" {
		out["error"] = j.Error
	}
	if j.RowCounts != nil {
		out["row_counts"] = j.RowCounts
	}
	if j.HasFile {
		out["filename"] = j.Filename
		out["size_bytes"] = j.SizeBytes
	} else if j.Status == "completed" {
		// Completed, but the file was purged after ExportFileTTL.
		out["result_url"] = ""
		out["expired"] = true
	}
	return out
}

// GetExportJob reads a job. Unknown or malformed ids are pgx.ErrNoRows.
func (r *Repository) GetExportJob(ctx context.Context, id string) (ExportJob, error) {
	var j ExportJob
	var errMsg, filename *string
	var size *int
	var counts []byte
	err := r.db(ctx).QueryRow(ctx, `
		SELECT j.id::text, j.page, j.range_key, j.formats, j.status, COALESCE(j.result_url,''), j.error,
		       j.requested_by, j.row_counts, f.filename, f.size_bytes, j.created_at, j.completed_at
		  FROM crm_export_jobs j
		  LEFT JOIN crm_export_files f ON f.job_id = j.id
		 WHERE j.id::text = $1
	`, id).Scan(&j.ID, &j.Page, &j.Range, &j.Formats, &j.Status, &j.ResultURL, &errMsg,
		&j.RequestedBy, &counts, &filename, &size, &j.CreatedAt, &j.CompletedAt)
	if err != nil {
		return j, err
	}
	if errMsg != nil {
		j.Error = *errMsg
	}
	if len(counts) > 0 {
		_ = json.Unmarshal(counts, &j.RowCounts)
	}
	if filename != nil {
		j.HasFile = true
		j.Filename = *filename
		if size != nil {
			j.SizeBytes = *size
		}
	}
	return j, nil
}

// ExportFileContent returns a job's stored file. pgx.ErrNoRows when there is none.
func (r *Repository) ExportFileContent(ctx context.Context, jobID string) (ExportFile, error) {
	var f ExportFile
	err := r.db(ctx).QueryRow(ctx, `
		SELECT filename, content_type, content FROM crm_export_files WHERE job_id::text = $1
	`, jobID).Scan(&f.Filename, &f.ContentType, &f.Content)
	return f, err
}
