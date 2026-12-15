package financeclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Finance's inventory items become products: code, name, unit and the sales
// price (a number or a string), active unless Draft or Inactive; items with
// no code are skipped.
func TestListProductsReadsInventoryItems(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/app/inventory/inventory-items" {
			t.Errorf("path = %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"items":[
			{"id":"1","code":"FAQ-01","name":"Robusta FAQ","unit":"kg","salesPrice":"7,500","status":"Active"},
			{"id":"2","code":"AA-01","name":"Arabica AA","salesPrice":12000,"status":"Inactive"},
			{"id":"3","code":"","name":"No code","salesPrice":1,"status":"Active"}
		],"total":3}`))
	}))
	defer srv.Close()
	got, err := New(Config{BaseURL: srv.URL}).ListProducts(context.Background(), "UGX")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d products, want 2 (no-code item skipped): %+v", len(got), got)
	}
	if p := got[0]; p.Code != "FAQ-01" || p.Name != "Robusta FAQ" || p.Unit != "kg" || p.Price != 7500 || p.Currency != "UGX" || !p.Active {
		t.Errorf("first product = %+v", p)
	}
	if p := got[1]; p.Price != 12000 || p.Active {
		t.Errorf("inactive product = %+v, want price 12000 and not active", p)
	}
}

func TestListProductsDisabledWithoutAddress(t *testing.T) {
	if _, err := New(Config{}).ListProducts(context.Background(), "UGX"); err == nil {
		t.Fatal("want an error when finance has no address")
	}
}
