package financeclient

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Finance's stock items become products: code, name, unit, list price and
// currency. Spares, equipment and consumables are not for sale; unclassified
// items (copied from finance's old inventory list) and raw materials are.
// Only active items are for sale.
func TestListProductsReadsStockItems(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/stock-items" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if r.URL.Query().Get("offset") != "0" {
			t.Errorf("read a second page after a short first one: %s", r.URL.RawQuery)
		}
		_, _ = w.Write([]byte(`{"items":[
			{"id":"1","code":"FAQ-01","name":"Robusta FAQ","uom":"kg","material_class":"raw_material","list_price":"7500.00","currency":"ugx","status":"active"},
			{"id":"2","code":"AA-01","name":"Arabica AA","material_class":"finished_good","list_price":"12000","currency":"USD","status":"retired"},
			{"id":"3","code":"OLD-1","name":"","material_class":null,"list_price":null,"currency":"","status":"active"},
			{"id":"4","code":"FLT-9","name":"Oil filter","material_class":"spare_part","list_price":"50","status":"active"},
			{"id":"5","code":"","name":"No code","status":"active"}
		],"count":5}`))
	}))
	defer srv.Close()
	got, err := New(Config{BaseURL: srv.URL}).ListProducts(context.Background(), "UGX")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d products, want 3 (spare part and no-code item skipped): %+v", len(got), got)
	}
	if p := got[0]; p.Code != "FAQ-01" || p.Name != "Robusta FAQ" || p.Unit != "kg" || p.Price != 7500 || p.Currency != "UGX" || !p.Active {
		t.Errorf("first product = %+v", p)
	}
	if p := got[1]; p.Price != 12000 || p.Currency != "USD" || p.Active || p.Status != "retired" {
		t.Errorf("retired product = %+v", p)
	}
	if p := got[2]; p.Name != "OLD-1" || p.Price != 0 || p.Currency != "UGX" || !p.Active {
		t.Errorf("unclassified product = %+v", p)
	}
}

// A full page means there may be more: the next page is read too.
func TestListProductsReadsEveryPage(t *testing.T) {
	var offsets []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		offsets = append(offsets, r.URL.Query().Get("offset"))
		n := productPage
		if r.URL.Query().Get("offset") != "0" {
			n = 1
		}
		items := make([]string, n)
		for i := range items {
			items[i] = fmt.Sprintf(`{"id":"%s-%d","code":"C%s-%d","status":"active"}`, r.URL.Query().Get("offset"), i, r.URL.Query().Get("offset"), i)
		}
		_, _ = w.Write([]byte(`{"items":[` + strings.Join(items, ",") + `]}`))
	}))
	defer srv.Close()
	got, err := New(Config{BaseURL: srv.URL}).ListProducts(context.Background(), "UGX")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != productPage+1 || strings.Join(offsets, ",") != fmt.Sprintf("0,%d", productPage) {
		t.Fatalf("got %d products over offsets %v", len(got), offsets)
	}
}

func TestListProductsDisabledWithoutAddress(t *testing.T) {
	if _, err := New(Config{}).ListProducts(context.Background(), "UGX"); err == nil {
		t.Fatal("want an error when finance has no address")
	}
}
