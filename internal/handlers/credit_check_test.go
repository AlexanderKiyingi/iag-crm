package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/iag/crm/backend/internal/config"
	"github.com/iag/crm/backend/internal/ctxkeys"
	"github.com/iag/crm/backend/internal/financeclient"
	"github.com/iag/crm/backend/internal/platformauth"
	"github.com/iag/crm/backend/internal/store"
)

// financeStub answers Finance's credit-check with the given body and counts calls.
func financeStub(t *testing.T, status int, body string, calls *int32, got *map[string]any) *financeclient.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(calls, 1)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/ar/customers/CUS-1/credit-check" {
			t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
		}
		if got != nil {
			_ = json.NewDecoder(r.Body).Decode(got)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return financeclient.New(financeclient.Config{BaseURL: srv.URL})
}

func holdWith(sources ...string) store.CreditHold {
	return store.CreditHold{CustomerCode: "CUS-1", CustomerName: "Kampala Premium Beverages", OnHold: true, Sources: sources, Reason: "Invoices 60 days overdue"}
}

func decide(h *API, hold store.CreditHold) (refused bool, code int, body string) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/quotes/x/sign", nil)
	c.Set(ctxkeys.Claims, &platformauth.Claims{Email: "rep@iag.test"})
	refused = h.refuseForHold(c, hold, creditOrder{Amount: 450000, Currency: "UGX", Ref: "QT-9"})
	return refused, w.Code, w.Body.String()
}

func TestCreditLimitHold_OverrideAllows(t *testing.T) {
	var calls int32
	var got map[string]any
	h := &API{Cfg: config.Config{FinanceCreditCheckEnabled: true}, Finance: financeStub(t, 200, `{"enabled":true,"allowed":true,"overLimit":true,"overridden":true}`, &calls, &got)}
	if refused, _, _ := decide(h, holdWith(store.CreditSourceCreditLimit)); refused {
		t.Fatal("action refused although Finance allowed it")
	}
	if got["amount"] != "450000" || got["currency"] != "UGX" || got["source"] != "crm" || got["orderRef"] != "QT-9" || got["raisedBy"] != "rep@iag.test" {
		t.Fatalf("credit-check body = %v", got)
	}
}

func TestCreditLimitHold_FinanceRefuses(t *testing.T) {
	var calls int32
	h := &API{Cfg: config.Config{FinanceCreditCheckEnabled: true}, Finance: financeStub(t, 200, `{"enabled":true,"allowed":false,"overLimit":true}`, &calls, nil)}
	refused, code, body := decide(h, holdWith(store.CreditSourceCreditLimit))
	if !refused || code != http.StatusConflict || !strings.Contains(body, "is over its credit limit; ask Finance for a credit override for this order.") {
		t.Fatalf("refused=%v code=%d body=%s", refused, code, body)
	}
}

func TestCreditLimitHold_FinanceUnreachableFailsClosed(t *testing.T) {
	var calls int32
	for name, c := range map[string]*financeclient.Client{
		"500":  financeStub(t, 500, `boom`, &calls, nil),
		"down": financeclient.New(financeclient.Config{BaseURL: "http://127.0.0.1:1"}),
	} {
		h := &API{Cfg: config.Config{FinanceCreditCheckEnabled: true}, Finance: c}
		refused, code, body := decide(h, holdWith(store.CreditSourceCreditLimit))
		if !refused || code != http.StatusServiceUnavailable || !strings.Contains(body, "credit check for Kampala Premium Beverages couldn't be done") || !strings.Contains(body, "try again") {
			t.Fatalf("%s: refused=%v code=%d body=%s", name, refused, code, body)
		}
	}
}

func TestDunningHoldStillBlocks(t *testing.T) {
	var calls int32
	h := &API{Cfg: config.Config{FinanceCreditCheckEnabled: true}, Finance: financeStub(t, 200, `{"allowed":true}`, &calls, nil)}
	for _, sources := range [][]string{{store.CreditSourceDunning}, {store.CreditSourceCreditLimit, store.CreditSourceDunning}, nil} {
		refused, code, _ := decide(h, holdWith(sources...))
		if !refused || code != http.StatusConflict {
			t.Fatalf("sources %v: refused=%v code=%d", sources, refused, code)
		}
	}
	if calls != 0 {
		t.Fatalf("Finance asked %d times for a dunning hold", calls)
	}
}

func TestCreditLimitHold_SwitchOffKeepsToday(t *testing.T) {
	var calls int32
	fin := financeStub(t, 200, `{"allowed":true}`, &calls, nil)
	for name, h := range map[string]*API{
		"switch off":  {Cfg: config.Config{}, Finance: fin},
		"no finance":  {Cfg: config.Config{FinanceCreditCheckEnabled: true}, Finance: financeclient.New(financeclient.Config{})},
		"nil finance": {Cfg: config.Config{FinanceCreditCheckEnabled: true}},
	} {
		refused, code, body := decide(h, holdWith(store.CreditSourceCreditLimit))
		if !refused || code != http.StatusConflict || !strings.Contains(body, "ask Finance for a credit override") {
			t.Fatalf("%s: refused=%v code=%d body=%s", name, refused, code, body)
		}
	}
	if calls != 0 {
		t.Fatalf("Finance asked %d times with the check off", calls)
	}
}
