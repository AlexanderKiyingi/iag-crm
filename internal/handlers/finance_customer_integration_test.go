package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/iag/crm/backend/internal/financeclient"
	"github.com/iag/crm/backend/internal/store"
)

// Linking an account to a finance customer: only to one finance has, stored as
// finance spells it, refused when finance cannot be asked, and removable.
func TestLinkAccountToFinanceCustomer(t *testing.T) {
	_, repo, tag := credEnv(t)
	down := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down || r.URL.Path != "/v1/customers" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(`{"items":[{"code":"CUS 0001","name":"SHERATON KAMPALA HOTEL","currency":"UGX"},{"code":"","name":"No code"}]}`))
	}))
	defer srv.Close()
	api := &API{Repo: repo, Finance: financeclient.New(financeclient.Config{BaseURL: srv.URL})}
	r := credRouter(api)
	r.PUT("/accounts/:id/finance-customer", api.PutAccountFinanceCustomer)
	r.GET("/finance/customers", api.FinanceCustomersList)

	acct, err := repo.CreateAccount(context.Background(), store.AccountInput{Name: "CL Buyer " + tag + " Sheraton"})
	if err != nil {
		t.Fatal(err)
	}
	path := "/accounts/" + acct.ID + "/finance-customer"
	stored := func() string {
		t.Helper()
		a, err := repo.GetAccount(context.Background(), acct.ID)
		if err != nil {
			t.Fatal(err)
		}
		return a.FinanceCustomerRef
	}
	put := func(p, body string, want int, link string) {
		t.Helper()
		if code, out := call(r, "PUT", p, body); code != want {
			t.Errorf("PUT %s = %d %s, want %d", body, code, out, want)
		}
		if got := stored(); got != link {
			t.Errorf("after %s: linked to %q, want %q", body, got, link)
		}
	}

	code, out := call(r, "GET", "/finance/customers", "")
	var list struct {
		Data      []financeclient.Customer `json:"data"`
		Connected bool                     `json:"connected"`
	}
	if json.Unmarshal([]byte(out), &list); code != 200 || !list.Connected || len(list.Data) != 1 || list.Data[0].Code != "CUS 0001" {
		t.Fatalf("customers = %d %s", code, out)
	}

	put(path, `{"code":"CUS-9999"}`, 422, "")
	put(path, `{}`, 400, "")
	put(path, `{"code":" cus 0001 "}`, 200, "CUS 0001")
	put("/accounts/00000000-0000-0000-0000-000000000000/finance-customer", `{"code":"CUS 0001"}`, 404, "CUS 0001")
	down = true
	put(path, `{"code":"CUS 0001"}`, 502, "CUS 0001")
	put(path, `{"code":""}`, 200, "") // removing the link does not need finance
	api.Finance = financeclient.New(financeclient.Config{})
	put(path, `{"code":"CUS 0001"}`, 503, "")
	if code, out := call(r, "GET", "/finance/customers", ""); code != 200 || !strings.Contains(out, `"connected":false`) {
		t.Errorf("not connected = %d %s", code, out)
	}
}
