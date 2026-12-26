package handlers

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"

	"github.com/iag/crm/backend/internal/ctxkeys"
	"github.com/iag/crm/backend/internal/platformauth"
	"github.com/iag/crm/backend/internal/store"
)

func TestIntegration_DraftsArePrivateToTheirOwner(t *testing.T) {
	repo, pool := handlerTestRepo(t)
	if _, err := pool.Exec(context.Background(), `TRUNCATE crm_form_drafts`); err != nil {
		t.Fatal(err)
	}
	api := &API{Repo: repo}
	call := func(user, method, path, body string) (int, map[string]any) {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set(ctxkeys.Claims, &platformauth.Claims{Email: user + "@iag.test", RegisteredClaims: jwt.RegisteredClaims{Subject: user}})
		})
		r.GET("/drafts", api.ListDrafts)
		r.PUT("/drafts", api.SaveDraft)
		r.DELETE("/drafts/:id", api.DeleteDraft)
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	code, d := call("ann", "PUT", "/drafts", `{"id":"","module":"crm","entity":"leads","title":"Acme","data":{"name":"Acme"}}`)
	if code != 200 || d["title"] != "Acme" {
		t.Fatalf("create: %d %v", code, d)
	}
	id := d["id"].(string)
	if code, d = call("ann", "PUT", "/drafts", `{"id":"`+id+`","module":"crm","entity":"leads","title":"Acme 2","data":{"name":"Acme 2"}}`); code != 200 || d["id"] != id {
		t.Fatalf("update: %d %v", code, d)
	}
	list := func(user string) int {
		_, l := call(user, "GET", "/drafts?module=crm&entity=leads", "")
		return len(l["data"].([]any))
	}
	if list("ann") != 1 || list("ben") != 0 {
		t.Error("drafts are not private")
	}
	if code, _ = call("ben", "PUT", "/drafts", `{"id":"`+id+`","module":"crm","entity":"leads","data":{}}`); code != 404 {
		t.Errorf("another person's update: %d, want 404", code)
	}
	if code, _ = call("ben", "DELETE", "/drafts/"+id, ""); code != 404 {
		t.Errorf("another person's delete: %d, want 404", code)
	}
	for name, body := range map[string]string{
		"no entity": `{"module":"crm","data":{}}`, "data not an object": `{"module":"crm","entity":"leads","data":[1]}`,
		"too large": `{"module":"crm","entity":"leads","data":{"x":"` + strings.Repeat("a", store.MaxFormDraftBytes) + `"}}`,
	} {
		if code, _ = call("ann", "PUT", "/drafts", body); code != 400 {
			t.Errorf("%s: %d, want 400", name, code)
		}
	}
	if code, _ = call("ann", "DELETE", "/drafts/"+id, ""); code != 204 || list("ann") != 0 {
		t.Errorf("delete: %d", code)
	}
}
