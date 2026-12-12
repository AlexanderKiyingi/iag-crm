package router

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	crmDB "github.com/iag/crm/backend/db"
	"github.com/iag/crm/backend/internal/aiclient"
	"github.com/iag/crm/backend/internal/auth"
	"github.com/iag/crm/backend/internal/ctxkeys"
	"github.com/iag/crm/backend/internal/handlers"
	"github.com/iag/crm/backend/internal/migrate"
	"github.com/iag/crm/backend/internal/platformauth"
	"github.com/iag/crm/backend/internal/store"
)

// intelEngine mounts the export, diagnostics, signals and copilot routes with
// the same permissions router.New gives them, and claims injected.
func intelEngine(api *handlers.API, claims *platformauth.Claims) *gin.Engine {
	gin.SetMode(gin.TestMode)
	auth.SetStrictRBAC(true)
	r := gin.New()
	v1 := r.Group("/v1")
	v1.Use(func(c *gin.Context) {
		if claims != nil {
			c.Set(ctxkeys.Claims, claims)
		}
		c.Next()
	})
	v1.POST("/exports/views/:page", auth.RequirePerm("exports.create"), api.ExportView)
	v1.GET("/exports/jobs/:id", auth.RequirePerm("exports.read"), api.GetExportJob)
	v1.GET("/exports/jobs/:id/download", auth.RequirePerm("exports.read"), api.DownloadExport)
	v1.GET("/insights/signals", auth.RequirePerm("insights.read"), api.InsightsSignals)
	v1.GET("/ai/suggestions", auth.RequirePerm("ai.read"), api.AISuggestions)
	v1.POST("/ai/copilot/chat", auth.RequirePerm("ai.create"), api.AICopilotChat)
	return r
}

var intelPerms = []string{"exports.create", "exports.read", "insights.read", "ai.read", "ai.create"}

func intelClaims(sub, email, group string) *platformauth.Claims {
	c := &platformauth.Claims{Email: email, Groups: []string{group}, Permissions: intelPerms}
	c.Subject = sub
	return c
}

func TestRouterBuildsWithExportDownload(t *testing.T) {
	r := New(Options{})
	for _, rt := range r.Routes() {
		if rt.Method == http.MethodGet && rt.Path == "/v1/exports/jobs/:id/download" {
			return
		}
	}
	t.Fatal("GET /v1/exports/jobs/:id/download is not registered")
}

func TestIntelligenceRoutesArePermissionGated(t *testing.T) {
	none := intelEngine(&handlers.API{}, &platformauth.Claims{Email: "x@y", Permissions: []string{"deals.read"}})
	for _, c := range []struct{ method, path string }{
		{http.MethodPost, "/v1/exports/views/deals"},
		{http.MethodGet, "/v1/exports/jobs/00000000-0000-0000-0000-000000000001/download"},
		{http.MethodGet, "/v1/insights/signals"},
		{http.MethodGet, "/v1/ai/suggestions"},
		{http.MethodPost, "/v1/ai/copilot/chat"},
	} {
		if code, _ := do(t, none, c.method, c.path, map[string]any{"message": "hi"}); code != http.StatusForbidden {
			t.Errorf("%s %s = %d, want 403", c.method, c.path, code)
		}
	}
}

// A sales rep whose token carries no email must not be widened to every
// owner (viewerScope's "" means unrestricted): these routes answer empty.
func TestIntelligenceFailsClosedForRepWithoutEmail(t *testing.T) {
	r := intelEngine(&handlers.API{}, intelClaims("sub-x", "", "crm-sales-rep"))
	if code, body := do(t, r, http.MethodGet, "/v1/ai/suggestions", nil); code != 200 || len(body["suggestions"].([]any)) != 0 {
		t.Errorf("suggestions: %d %v", code, body)
	}
	if code, _ := do(t, r, http.MethodGet, "/v1/ai/suggestions?deal_id=x", nil); code != 404 {
		t.Errorf("suggestions by deal: %d, want 404", code)
	}
	if code, body := do(t, r, http.MethodGet, "/v1/insights/signals", nil); code != 200 || len(body["data"].([]any)) != 0 {
		t.Errorf("signals: %d %v", code, body)
	}
	if code, _ := do(t, r, http.MethodPost, "/v1/exports/views/deals", map[string]any{"range": "all"}); code != 403 {
		t.Errorf("export: %d, want 403", code)
	}
}

func TestExportRejectsUnknownPageAndRange(t *testing.T) {
	r := intelEngine(&handlers.API{}, intelClaims("s", "m@x", "crm-sales-manager"))
	if code, _ := do(t, r, http.MethodPost, "/v1/exports/views/nope", map[string]any{}); code != 400 {
		t.Errorf("unknown page = %d", code)
	}
	if code, _ := do(t, r, http.MethodPost, "/v1/exports/views/deals", map[string]any{"range": "decade"}); code != 400 {
		t.Errorf("unknown range = %d", code)
	}
}

func intelPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := migrate.Up(ctx, pool, crmDB.Migrations()); err != nil {
		t.Fatal(err)
	}
	clean := func() {
		for _, q := range []string{
			`DELETE FROM crm_export_jobs WHERE requested_by LIKE 'sub:http-intel%'`,
			`DELETE FROM crm_activities WHERE owner LIKE '%@http.intel.test'`,
			`DELETE FROM crm_deals WHERE owner LIKE '%@http.intel.test'`,
		} {
			if _, err := pool.Exec(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
	}
	clean()
	t.Cleanup(clean)
	return pool
}

func seedHTTPDeal(t *testing.T, pool *pgxpool.Pool, repo *store.Repository, name, owner string) string {
	t.Helper()
	id := repo.NewID()
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO crm_deals (id, name, account_name, stage, probability, owner, currency, amount, close_date)
		VALUES ($1,$2,'Acct','negotiation',75,$3,'USD',9000, CURRENT_DATE - 3)`, id, name, owner); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestIntegration_ExportDownloadIsRequesterOnly(t *testing.T) {
	pool := intelPool(t)
	repo := store.New(pool)
	seedHTTPDeal(t, pool, repo, "HTTP Rep Deal", "rep@http.intel.test")
	seedHTTPDeal(t, pool, repo, "HTTP Other Deal", "other@http.intel.test")
	api := &handlers.API{Repo: repo}
	rep := intelEngine(api, intelClaims("http-intel-rep", "rep@http.intel.test", "crm-sales-rep"))
	other := intelEngine(api, intelClaims("http-intel-other", "other@http.intel.test", "crm-sales-rep"))
	mgr := intelEngine(api, intelClaims("http-intel-mgr", "boss@http.intel.test", "crm-sales-manager"))

	code, job := do(t, rep, http.MethodPost, "/v1/exports/views/deals", map[string]any{"range": "all", "format": "xlsx"})
	if code != http.StatusAccepted || job["status"] != "completed" || job["formats"] != "csv" || job["requested_formats"] != "xlsx" {
		t.Fatalf("queue: %d %v", code, job)
	}
	id := job["job_id"].(string)
	if job["result_url"] != "/v1/exports/jobs/"+id+"/download" {
		t.Fatalf("result_url %v", job["result_url"])
	}

	// The requester polls and downloads.
	if code, j := do(t, rep, http.MethodGet, "/v1/exports/jobs/"+id, nil); code != 200 || j["status"] != "completed" {
		t.Fatalf("poll: %d %v", code, j)
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/exports/jobs/"+id+"/download", nil)
	w := httptest.NewRecorder()
	rep.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("download: %d %s", w.Code, w.Body.String())
	}
	if cd := w.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, `attachment; filename="crm-deals-all-`) || !strings.HasSuffix(cd, `.csv"`) {
		t.Errorf("Content-Disposition %q", cd)
	}
	if !strings.Contains(w.Body.String(), "HTTP Rep Deal") || strings.Contains(w.Body.String(), "HTTP Other Deal") {
		t.Fatalf("download is not the rep's scoped data:\n%s", w.Body.String())
	}

	// Nobody else — not another rep, not a manager — can see or fetch it.
	for name, eng := range map[string]*gin.Engine{"other rep": other, "manager": mgr} {
		if code, _ := do(t, eng, http.MethodGet, "/v1/exports/jobs/"+id, nil); code != 404 {
			t.Errorf("%s poll = %d, want 404", name, code)
		}
		if code, _ := do(t, eng, http.MethodGet, "/v1/exports/jobs/"+id+"/download", nil); code != 404 {
			t.Errorf("%s download = %d, want 404", name, code)
		}
	}

	// A purged file answers 410, and the job says it expired.
	if _, err := pool.Exec(context.Background(), `DELETE FROM crm_export_files WHERE job_id::text = $1`, id); err != nil {
		t.Fatal(err)
	}
	if code, _ := do(t, rep, http.MethodGet, "/v1/exports/jobs/"+id+"/download", nil); code != http.StatusGone {
		t.Errorf("expired download = %d, want 410", code)
	}
	if _, j := do(t, rep, http.MethodGet, "/v1/exports/jobs/"+id, nil); j["expired"] != true || j["result_url"] != "" {
		t.Errorf("expired job: %v", j)
	}
}

func TestIntegration_SuggestionsByDeal(t *testing.T) {
	pool := intelPool(t)
	repo := store.New(pool)
	mine := seedHTTPDeal(t, pool, repo, "HTTP Rep Deal", "rep@http.intel.test")
	theirs := seedHTTPDeal(t, pool, repo, "HTTP Other Deal", "other@http.intel.test")
	rep := intelEngine(&handlers.API{Repo: repo}, intelClaims("http-intel-rep", "rep@http.intel.test", "crm-sales-rep"))

	code, body := do(t, rep, http.MethodGet, "/v1/ai/suggestions?deal_id="+mine, nil)
	if code != 200 || body["deal_id"] != mine || len(body["suggestions"].([]any)) == 0 {
		t.Fatalf("own deal: %d %v", code, body)
	}
	first := body["suggestions"].([]any)[0].(map[string]any)
	for _, k := range []string{"type", "title", "deal_id", "account", "stage", "priority", "rule", "reason", "severity"} {
		if _, ok := first[k]; !ok {
			t.Errorf("suggestion lacks %q", k)
		}
	}
	if code, _ := do(t, rep, http.MethodGet, "/v1/ai/suggestions?deal_id="+theirs, nil); code != 404 {
		t.Errorf("other rep's deal = %d, want 404", code)
	}
	_, list := do(t, rep, http.MethodGet, "/v1/ai/suggestions", nil)
	for _, s := range list["suggestions"].([]any) {
		if s.(map[string]any)["deal_id"] == theirs {
			t.Fatal("list leaked another rep's deal")
		}
	}
}

// fakeAI is an AI platform stand-in that records the system prompt.
type fakeAI struct {
	mu     sync.Mutex
	system string
	status int
	text   string
}

func (f *fakeAI) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/completions" {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var in struct{ System string }
		_ = json.Unmarshal(raw, &in)
		f.mu.Lock()
		f.system = in.System
		status, text := f.status, f.text
		f.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":"forbidden"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"text": text})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestCopilotUnavailableWhenNotConfigured(t *testing.T) {
	r := intelEngine(&handlers.API{}, intelClaims("s", "", "crm-sales-rep"))
	code, body := do(t, r, http.MethodPost, "/v1/ai/copilot/chat", map[string]any{"message": "what next?"})
	if code != 200 || body["source"] != "unavailable" || body["reply"] != "" ||
		body["unavailable_reason"] != "not_configured" || body["message"] != handlers.CopilotUnavailableMessage {
		t.Fatalf("not configured: %d %v", code, body)
	}
	if strings.Contains(body["message"].(string), "negotiation-stage deals") {
		t.Fatal("the canned advice is back")
	}
}

func TestCopilotUpstreamErrorIsReportedNotFaked(t *testing.T) {
	ai := &fakeAI{status: http.StatusForbidden}
	srv := ai.server(t)
	api := &handlers.API{AI: aiclient.New(aiclient.Config{BaseURL: srv.URL})}
	// Rep with no email: the store is never asked (fail closed), so no DB is needed.
	r := intelEngine(api, intelClaims("s", "", "crm-sales-rep"))
	code, body := do(t, r, http.MethodPost, "/v1/ai/copilot/chat", map[string]any{"message": "what next?"})
	if code != 200 || body["source"] != "unavailable" || body["reply"] != "" || body["unavailable_reason"] != "upstream_error" {
		t.Fatalf("upstream 403: %d %v", code, body)
	}
	ai.mu.Lock()
	ai.status, ai.text = 0, "Call Acme today."
	ai.mu.Unlock()
	code, body = do(t, r, http.MethodPost, "/v1/ai/copilot/chat", map[string]any{"message": "what next?"})
	if code != 200 || body["source"] != "ai" || body["reply"] != "Call Acme today." {
		t.Fatalf("model answer: %d %v", code, body)
	}
}

func TestIntegration_CopilotPromptIsCallerScoped(t *testing.T) {
	pool := intelPool(t)
	repo := store.New(pool)
	seedHTTPDeal(t, pool, repo, "HTTP Rep Deal", "rep@http.intel.test")
	seedHTTPDeal(t, pool, repo, "HTTP Other Deal", "other@http.intel.test")
	ai := &fakeAI{text: "ok"}
	srv := ai.server(t)
	api := &handlers.API{Repo: repo, AI: aiclient.New(aiclient.Config{BaseURL: srv.URL})}
	rep := intelEngine(api, intelClaims("http-intel-rep", "rep@http.intel.test", "crm-sales-rep"))

	code, body := do(t, rep, http.MethodPost, "/v1/ai/copilot/chat", map[string]any{"message": "what next?"})
	if code != 200 || body["source"] != "ai" {
		t.Fatalf("chat: %d %v", code, body)
	}
	ai.mu.Lock()
	system := ai.system
	ai.mu.Unlock()
	if !strings.Contains(system, "HTTP Rep Deal") {
		t.Errorf("prompt lacks the rep's own deal:\n%s", system)
	}
	if strings.Contains(system, "HTTP Other Deal") {
		t.Fatalf("prompt leaked another rep's deal:\n%s", system)
	}
	for _, a := range body["actions"].([]any) {
		if strings.Contains(a.(map[string]any)["label"].(string), "HTTP Other Deal") {
			t.Fatal("actions leaked another rep's deal")
		}
	}
}
