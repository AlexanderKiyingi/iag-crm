package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alvor-technologies/iag-platform-go/apierr"
	"github.com/iag/crm/backend/internal/aiclient"
	"github.com/iag/crm/backend/internal/middleware"
	"github.com/iag/crm/backend/internal/store"
)

// Exports, deal diagnostics, buying/risk signals and the AI copilot. Every
// one is confined to what the caller may see on the list endpoints
// (viewerScope), and none of them invents an answer it does not have.

// scopeOrDeny is viewerScope, failing closed: a scoped caller (sales rep)
// whose token carries no email would get "" — unrestricted — from
// viewerScope. Here that caller gets ok=false and sees nothing.
func scopeOrDeny(c *gin.Context) (scope string, ok bool) {
	scope = viewerScope(c)
	if scope == "" && callerIsScoped(c) {
		return "", false
	}
	return scope, true
}

// ---- exports --------------------------------------------------------------

// exportGenerateTimeout bounds generation inside the request; the server's
// write timeout is 30 s.
const exportGenerateTimeout = 20 * time.Second

// requesterKey identifies the caller for export ownership: the JWT subject,
// else the email, else the service client id. "" when the token carries none.
func requesterKey(c *gin.Context) string {
	claims, ok := middleware.Claims(c)
	if !ok || claims == nil {
		return ""
	}
	if s := strings.TrimSpace(claims.Subject); s != "" {
		return "sub:" + s
	}
	if e := strings.TrimSpace(claims.Email); e != "" {
		return "email:" + strings.ToLower(e)
	}
	if id := strings.TrimSpace(claims.ClientID); id != "" {
		return "client:" + id
	}
	return ""
}

// ExportView is POST /exports/views/:page. It generates the file in the
// request (CSV per entity, zipped when there is more than one) from the
// caller's owner-scoped records, stores it, and answers 202 with the job —
// already completed or failed, so a poll of GET /exports/jobs/:id sees the
// final state at once.
func (h *API) ExportView(c *gin.Context) {
	page := strings.ToLower(strings.TrimSpace(c.Param("page")))
	if page == "" {
		page = "overview"
	}
	if store.ExportPageEntities(page) == nil {
		badRequest(c, "unknown export page; one of: "+strings.Join(store.ExportPages(), ", "))
		return
	}
	var in struct {
		Range  string `json:"range"`
		Format string `json:"format"`
	}
	_ = c.ShouldBindJSON(&in)
	if in.Range == "" {
		in.Range = c.Query("range")
	}
	in.Range = strings.ToLower(strings.TrimSpace(in.Range))
	if in.Range == "" {
		in.Range = "week"
	}
	if !store.ValidExportRange(in.Range) {
		badRequest(c, "unknown range; one of: "+strings.Join(store.ExportRanges, ", "))
		return
	}
	scope, scoped := scopeOrDeny(c)
	requester := requesterKey(c)
	if requester == "" || !scoped {
		apierr.JSONStatus(c, http.StatusForbidden, "the token does not identify a requester, so the export could not be owned")
		return
	}
	jobID := uuid.NewString()
	// Only CSV is produced. The requested format is echoed back, but the job
	// records what was actually made.
	if err := h.Repo.CreateExportJob(c.Request.Context(), jobID, page, in.Range, "csv", requester); err != nil {
		slog.Error("export job create", "err", err)
		apierr.JSONStatus(c, http.StatusInternalServerError, "export job could not be created")
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), exportGenerateTimeout)
	defer cancel()
	if err := h.Repo.RunExportJob(ctx, store.ExportRequest{
		JobID: jobID, Page: page, Range: in.Range, RequestedBy: requester, ScopeOwner: scope,
	}); err != nil {
		slog.Warn("export generation failed", "job", jobID, "page", page, "range", in.Range, "err", err)
	}
	job, err := h.Repo.GetExportJob(c.Request.Context(), jobID)
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "export job could not be read")
		return
	}
	h.recordAudit(c, "ExportGenerated", fmt.Sprintf("page=%s range=%s job=%s status=%s", page, in.Range, jobID, job.Status))
	body := job.Map()
	body["job_id"] = job.ID
	body["requested_formats"] = in.Format
	body["eta_sec"] = 0
	c.JSON(http.StatusAccepted, body)
}

// loadOwnExportJob fetches a job and answers 404 unless the caller requested
// it — another user's export does not exist as far as this caller can tell.
func (h *API) loadOwnExportJob(c *gin.Context) (store.ExportJob, bool) {
	job, err := h.Repo.GetExportJob(c.Request.Context(), c.Param("id"))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return job, false
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "export job failed")
		return job, false
	}
	if me := requesterKey(c); me == "" || job.RequestedBy != me {
		notFound(c)
		return job, false
	}
	return job, true
}

// GetExportJob is GET /exports/jobs/:id.
func (h *API) GetExportJob(c *gin.Context) {
	job, ok := h.loadOwnExportJob(c)
	if !ok {
		return
	}
	c.JSON(http.StatusOK, job.Map())
}

// DownloadExport is GET /exports/jobs/:id/download: the stored file, to its
// requester only.
func (h *API) DownloadExport(c *gin.Context) {
	job, ok := h.loadOwnExportJob(c)
	if !ok {
		return
	}
	if job.Status != "completed" {
		msg := "the export is " + job.Status
		if job.Error != "" {
			msg += ": " + job.Error
		}
		apierr.JSONStatus(c, http.StatusConflict, msg)
		return
	}
	f, err := h.Repo.ExportFileContent(c.Request.Context(), job.ID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			apierr.JSONStatus(c, http.StatusGone, "the export file has expired; export again")
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "export download failed")
		return
	}
	c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, f.Filename))
	c.Header("Cache-Control", "private, no-store")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Data(http.StatusOK, f.ContentType, f.Content)
}

// ---- deal diagnostics -----------------------------------------------------

func queryLimit(c *gin.Context, def, max int) int {
	n, err := strconv.Atoi(c.Query("limit"))
	if err != nil || n <= 0 {
		return def
	}
	if n > max {
		return max
	}
	return n
}

func findingMaps(fs []store.Finding) []map[string]any {
	out := make([]map[string]any, 0, len(fs))
	for _, f := range fs {
		out = append(out, f.Map())
	}
	return out
}

// AISuggestions is GET /ai/suggestions[?deal_id=][&limit=]: rule-based deal
// diagnostics (store/diagnostics.go) over the deals the caller can see. With
// deal_id, that deal's findings, or 404 when the caller cannot see it.
func (h *API) AISuggestions(c *gin.Context) {
	dealID := strings.TrimSpace(c.Query("deal_id"))
	limit := queryLimit(c, 20, 100)
	if dealID != "" {
		limit = 0
	}
	now := time.Now().UTC()
	scope, ok := scopeOrDeny(c)
	if !ok {
		if dealID != "" {
			notFound(c)
			return
		}
		c.JSON(http.StatusOK, gin.H{"suggestions": []map[string]any{}, "deals_checked": 0,
			"rules": store.DiagnosticRules, "source": "rules", "generated_at": now})
		return
	}
	findings, checked, err := h.Repo.DealDiagnostics(c.Request.Context(), scope, dealID, now, limit)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "ai suggestions failed")
		return
	}
	body := gin.H{
		"suggestions":   findingMaps(findings),
		"deals_checked": checked,
		"rules":         store.DiagnosticRules,
		"source":        "rules",
		"generated_at":  now,
	}
	if dealID != "" {
		body["deal_id"] = dealID
	}
	c.JSON(http.StatusOK, body)
}

// ---- signals --------------------------------------------------------------

// InsightsSignals is GET /insights/signals[?limit=], computed on read.
func (h *API) InsightsSignals(c *gin.Context) {
	now := time.Now().UTC()
	scope, ok := scopeOrDeny(c)
	if !ok {
		c.JSON(http.StatusOK, gin.H{"data": []map[string]any{}, "generated_at": now})
		return
	}
	sigs, err := h.Repo.ComputeSignals(c.Request.Context(), scope, now, queryLimit(c, 20, 100))
	if err != nil {
		slog.Error("signals", "err", err)
		apierr.JSONStatus(c, http.StatusInternalServerError, "signals failed")
		return
	}
	out := make([]map[string]any, 0, len(sigs))
	for _, s := range sigs {
		out = append(out, s.Map())
	}
	c.JSON(http.StatusOK, gin.H{"data": out, "generated_at": now})
}

// ---- copilot --------------------------------------------------------------

// Copilot answer sources.
const (
	CopilotSourceAI          = "ai"
	CopilotSourceUnavailable = "unavailable"
)

// CopilotUnavailableMessage is what the copilot says when the model did not
// answer. It is not advice: it says plainly that there is no answer.
const CopilotUnavailableMessage = "The AI assistant is not available right now, so there is no answer from the model. " +
	"Any deals listed come from rule-based checks on your pipeline, not from the AI."

// AICopilotChat is POST /ai/copilot/chat {message}. It answers
// {reply, source, actions[, message, unavailable_reason]}: reply is the
// model's text and source "ai", or reply is "" and source "unavailable" with
// an honest message. The prompt carries only deals the caller can see.
func (h *API) AICopilotChat(c *gin.Context) {
	var in struct {
		Message string `json:"message"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	in.Message = strings.TrimSpace(in.Message)
	if in.Message == "" {
		badRequest(c, "message is required")
		return
	}

	var findings []store.Finding
	if scope, ok := scopeOrDeny(c); ok {
		var err error
		findings, _, err = h.Repo.DealDiagnostics(c.Request.Context(), scope, "", time.Now().UTC(), 8)
		if err != nil {
			slog.Warn("ai copilot context", "err", err)
			findings = nil
		}
	}
	actions := copilotActions(findings)

	reason := ""
	answer := ""
	switch {
	case h.AI == nil || !h.AI.Enabled():
		reason = "not_configured"
	default:
		var aerr error
		answer, aerr = h.AI.Complete(c.Request.Context(), copilotSystemPrompt(findings), in.Message, 512)
		switch {
		case aerr != nil:
			reason = "upstream_error"
			slog.Warn("ai copilot upstream failed",
				"status", aiclient.UpstreamStatus(aerr), "url", h.AI.BaseURL(), "err", aerr)
		case strings.TrimSpace(answer) == "":
			reason = "empty_reply"
			slog.Warn("ai copilot upstream returned an empty reply", "url", h.AI.BaseURL())
		}
	}
	if reason != "" {
		c.JSON(http.StatusOK, gin.H{
			"reply": "", "source": CopilotSourceUnavailable, "message": CopilotUnavailableMessage,
			"unavailable_reason": reason, "actions": actions,
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{"reply": answer, "source": CopilotSourceAI, "actions": actions})
}

// copilotActions links each deal with a finding once, worst finding first.
func copilotActions(fs []store.Finding) []map[string]any {
	out := []map[string]any{}
	seen := map[string]bool{}
	for _, f := range fs {
		if seen[f.Deal.ID] {
			continue
		}
		seen[f.Deal.ID] = true
		out = append(out, map[string]any{
			"label": f.Title, "page": "deals", "id": f.Deal.ID, "reason": f.Reason, "severity": f.Severity,
		})
	}
	return out
}

// copilotSystemPrompt grounds the model in the caller's own pipeline: only
// findings on deals the caller can see (viewerScope) reach it.
func copilotSystemPrompt(fs []store.Finding) string {
	var b strings.Builder
	b.WriteString("You are the IAG CRM sales copilot. Answer concisely (2-4 sentences) and be action-oriented for a B2B sales team. ")
	b.WriteString("Only use the pipeline facts given here; if they do not answer the question, say so rather than guessing.\n")
	if len(fs) == 0 {
		b.WriteString("No issues were found on the user's open deals.\n")
		return b.String()
	}
	b.WriteString("Issues found on the user's open deals (rule-based checks):\n")
	for i, f := range fs {
		if i >= 8 {
			break
		}
		b.WriteString(fmt.Sprintf("- [%s] %s (%s, %s %.0f): %s\n",
			f.Severity, f.Title, f.Deal.Account, f.Deal.Currency, f.Deal.Amount, f.Reason))
	}
	return b.String()
}
