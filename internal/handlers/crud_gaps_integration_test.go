package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	crmDB "github.com/iag/crm/backend/db"
	"github.com/iag/crm/backend/internal/ctxkeys"
	"github.com/iag/crm/backend/internal/migrate"
	"github.com/iag/crm/backend/internal/platformauth"
	"github.com/iag/crm/backend/internal/store"
)

type crudGapsEnv struct {
	t    *testing.T
	pool *pgxpool.Pool
	repo *store.Repository
	r    *gin.Engine
}

func newCrudGapsEnv(t *testing.T) *crudGapsEnv {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	if _, err := migrate.Up(ctx, pool, crmDB.Migrations()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := store.New(pool)
	api := &API{Repo: repo}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(ctxkeys.Claims, &platformauth.Claims{Email: "md@crudgaps.test", Groups: []string{"md"}})
	})
	r.DELETE("/accounts/:id", api.DeleteAccount)
	r.DELETE("/contacts/:id", api.DeleteContact)
	r.DELETE("/leads/:id", api.DeleteLead)
	r.DELETE("/deals/:id", api.DeleteDeal)
	r.DELETE("/activities/:id", api.DeleteActivity)
	r.PATCH("/activities/:id", api.PatchActivity)
	r.GET("/deals/:id", api.GetDeal)
	r.POST("/leads/:id/convert", api.ConvertLead)
	r.POST("/sales-targets", api.CreateSalesTarget)
	r.PATCH("/sales-targets/:id", api.PatchSalesTarget)
	r.DELETE("/sales-targets/:id", api.DeleteSalesTarget)
	return &crudGapsEnv{t: t, pool: pool, repo: repo, r: r}
}

func (e *crudGapsEnv) call(method, path, body string) (int, string) {
	e.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	e.r.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

func (e *crudGapsEnv) audited(action, detail string) bool {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM crm_audit_entries WHERE action = $1 AND detail = $2`, action, detail).Scan(&n); err != nil {
		e.t.Fatalf("read audit: %v", err)
	}
	return n > 0
}

const missingID = "00000000-0000-0000-0000-00000000dead"

func TestIntegration_DeleteAccountIs409WhileReferenced(t *testing.T) {
	e := newCrudGapsEnv(t)
	ctx := context.Background()
	acct, err := e.repo.CreateAccount(ctx, store.AccountInput{Name: "Busy Customer " + time.Now().Format(time.RFC3339Nano)})
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	contact, err := e.repo.CreateContact(ctx, store.ContactInput{Name: "Pat", Email: "pat-" + acct.ID + "@example.com", AccountID: acct.ID})
	if err != nil {
		t.Fatalf("create contact: %v", err)
	}

	acctLabel := e.repo.AuditLabel(ctx, "account", acct.ID)
	if acctLabel == "" || strings.Contains(acctLabel, acct.ID) {
		t.Fatalf("account label = %q, want its name, not its id", acctLabel)
	}
	code, body := e.call(http.MethodDelete, "/accounts/"+acct.ID, "")
	if code != http.StatusConflict {
		t.Fatalf("delete referenced account: %d %s, want 409", code, body)
	}
	want := `{"error":{"code":"CONFLICT","message":"This customer still has 1 contact; move or delete them first"},"references":{"contacts":1}}`
	if body != want {
		t.Fatalf("409 body:\n got %s\nwant %s", body, want)
	}
	if e.audited("AccountDeleted", store.AuditDetail("account", acctLabel, "deleted")) {
		t.Fatalf("a refused delete was audited as done")
	}

	if code, body := e.call(http.MethodDelete, "/contacts/"+contact.ID, ""); code != http.StatusNoContent {
		t.Fatalf("delete contact: %d %s", code, body)
	}
	if code, body := e.call(http.MethodDelete, "/accounts/"+acct.ID, ""); code != http.StatusNoContent {
		t.Fatalf("delete freed account: %d %s", code, body)
	}
	if !e.audited("AccountDeleted", store.AuditDetail("account", acctLabel, "deleted")) {
		t.Fatalf("account delete not audited")
	}
	for _, path := range []string{"/accounts/" + acct.ID, "/accounts/" + missingID, "/accounts/not-a-uuid"} {
		if code, body := e.call(http.MethodDelete, path, ""); code != http.StatusNotFound {
			t.Fatalf("DELETE %s: %d %s, want 404", path, code, body)
		}
	}
}

// Deal, lead and activity deletes were never audited; unknown or malformed ids
// are 404 on every entity delete.
func TestIntegration_EntityDeletesAreAuditedAnd404WhenUnknown(t *testing.T) {
	e := newCrudGapsEnv(t)
	ctx := context.Background()
	deal, err := e.repo.CreateDeal(ctx, store.DealInput{Name: "Audit deal", Stage: "lead"})
	if err != nil {
		t.Fatalf("create deal: %v", err)
	}
	lead, err := e.repo.CreateLead(ctx, store.LeadInput{Name: "Audit lead", Email: "audit-lead@example.com"})
	if err != nil {
		t.Fatalf("create lead: %v", err)
	}
	act, err := e.repo.CreateActivity(ctx, store.ActivityInput{Type: "call", Subject: "Audit activity"})
	if err != nil {
		t.Fatalf("create activity: %v", err)
	}
	for _, c := range []struct{ path, action, kind, id, label string }{
		{"/deals/", "DealDeleted", "deal", deal.ID, "Audit deal"},
		{"/leads/", "LeadDeleted", "lead", lead.ID, "Audit lead"},
		{"/activities/", "ActivityDeleted", "activity", act.ID, "Audit activity"},
	} {
		if code, body := e.call(http.MethodDelete, c.path+c.id, ""); code != http.StatusNoContent {
			t.Fatalf("DELETE %s%s: %d %s", c.path, c.id, code, body)
		}
		if !e.audited(c.action, store.AuditDetail(c.kind, c.label, "deleted")) {
			t.Errorf("%s not audited", c.action)
		}
		for _, id := range []string{c.id, missingID, "not-a-uuid"} {
			if code, body := e.call(http.MethodDelete, c.path+id, ""); code != http.StatusNotFound {
				t.Errorf("DELETE %s%s: %d %s, want 404", c.path, id, code, body)
			}
		}
	}
	for _, id := range []string{missingID, "not-a-uuid"} {
		if code, body := e.call(http.MethodDelete, "/contacts/"+id, ""); code != http.StatusNotFound {
			t.Errorf("DELETE /contacts/%s: %d %s, want 404", id, code, body)
		}
	}
}

func TestIntegration_ConvertLeadTwiceIs409(t *testing.T) {
	e := newCrudGapsEnv(t)
	lead, err := e.repo.CreateLead(context.Background(), store.LeadInput{Name: "Double", Company: "Double Co", Email: "double@example.com"})
	if err != nil {
		t.Fatalf("create lead: %v", err)
	}
	code, body := e.call(http.MethodPost, "/leads/"+lead.ID+"/convert", `{}`)
	if code != http.StatusCreated {
		t.Fatalf("first convert: %d %s", code, body)
	}
	var deal struct {
		ID   string `json:"id"`
		Code string `json:"code"`
	}
	_ = json.Unmarshal([]byte(body), &deal)

	code, body = e.call(http.MethodPost, "/leads/"+lead.ID+"/convert", `{}`)
	if code != http.StatusConflict {
		t.Fatalf("second convert: %d %s, want 409", code, body)
	}
	if deal.Code == "" {
		t.Fatalf("converted deal has no number: %s", body)
	}
	// deal_code lets the app link the existing deal by its number.
	want := `{"deal_code":"` + deal.Code + `","deal_id":"` + deal.ID + `","error":{"code":"CONFLICT","message":"lead already converted"}}`
	if body != want {
		t.Fatalf("409 body:\n got %s\nwant %s", body, want)
	}
	if code, _ := e.call(http.MethodPost, "/leads/"+missingID+"/convert", `{}`); code != http.StatusNotFound {
		t.Fatalf("convert unknown lead: %d, want 404", code)
	}
}

func TestIntegration_PatchActivityReturnsTheUpdatedRow(t *testing.T) {
	e := newCrudGapsEnv(t)
	act, err := e.repo.CreateActivity(context.Background(), store.ActivityInput{Type: "call", Subject: "Follow up"})
	if err != nil {
		t.Fatalf("create activity: %v", err)
	}
	code, body := e.call(http.MethodPatch, "/activities/"+act.ID,
		`{"status":"done","subject":"Followed up","body":"Sent the price list","type":"email",
		  "occurred_at":"2026-12-02T08:00:00Z","due_at":null,"attrs":{"outcome":"Interested"}}`)
	if code != http.StatusOK {
		t.Fatalf("patch: %d %s", code, body)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got["id"] != act.ID || got["status"] != "done" || got["subject"] != "Followed up" ||
		got["body"] != "Sent the price list" || got["type"] != "email" {
		t.Fatalf("response is not the updated row: %s", body)
	}
	if at, _ := time.Parse(time.RFC3339, got["occurred_at"].(string)); !at.Equal(time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)) {
		t.Fatalf("response is not the updated row: %s", body)
	}
	if attrs, _ := got["attrs"].(map[string]any); attrs["outcome"] != "Interested" {
		t.Fatalf("attrs not in response: %s", body)
	}
	if !e.audited("ActivityUpdated", store.AuditDetail("activity", "Followed up", "updated")) {
		t.Fatalf("activity update not audited")
	}
	for _, c := range []struct {
		path, body string
		want       int
	}{
		{"/activities/" + missingID, `{"status":"done"}`, http.StatusNotFound},
		{"/activities/not-a-uuid", `{"status":"done"}`, http.StatusNotFound},
		{"/activities/" + act.ID, `{"subject":""}`, http.StatusBadRequest},
		{"/activities/" + act.ID, `{"occurred_at":""}`, http.StatusBadRequest},
		{"/activities/" + act.ID, `{"status":"Done"}`, http.StatusBadRequest},
	} {
		if code, body := e.call(http.MethodPatch, c.path, c.body); code != c.want {
			t.Errorf("PATCH %s %s: %d %s, want %d", c.path, c.body, code, body, c.want)
		}
	}
}

// The won dialog needs to tell "receivable booked" from "not booked", so the
// field is always present on a deal, empty until finance books it.
func TestIntegration_DealCarriesFinanceARRefEvenWhenEmpty(t *testing.T) {
	e := newCrudGapsEnv(t)
	deal, err := e.repo.CreateDeal(context.Background(), store.DealInput{Name: "AR deal", Stage: "lead"})
	if err != nil {
		t.Fatalf("create deal: %v", err)
	}
	code, body := e.call(http.MethodGet, "/deals/"+deal.ID, "")
	if code != http.StatusOK {
		t.Fatalf("get deal: %d %s", code, body)
	}
	var got map[string]any
	_ = json.Unmarshal([]byte(body), &got)
	if v, ok := got["finance_ar_ref"]; !ok || v != "" {
		t.Fatalf("finance_ar_ref = %v (present=%v), want present and empty", v, ok)
	}
}

func TestIntegration_SalesTargetWritesAreAudited(t *testing.T) {
	e := newCrudGapsEnv(t)
	code, body := e.call(http.MethodPost, "/sales-targets", `{"name":"Q1 quota","period":"2027-Q1","target_usd":1000}`)
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	var st struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal([]byte(body), &st)
	if code, body := e.call(http.MethodPatch, "/sales-targets/"+st.ID, `{"target_usd":2000}`); code != http.StatusOK {
		t.Fatalf("patch: %d %s", code, body)
	}
	if code, body := e.call(http.MethodDelete, "/sales-targets/"+st.ID, ""); code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", code, body)
	}
	for _, c := range []struct{ action, verb string }{
		{"SalesTargetCreated", "created"}, {"SalesTargetUpdated", "updated"}, {"SalesTargetDeleted", "deleted"},
	} {
		if !e.audited(c.action, store.AuditDetail("sales_target", "Q1 quota", c.verb)) {
			t.Errorf("%s not audited", c.action)
		}
	}
}
