package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	crmDB "github.com/iag/crm/backend/db"
	"github.com/iag/crm/backend/internal/config"
	"github.com/iag/crm/backend/internal/financeclient"
	"github.com/iag/crm/backend/internal/migrate"
	"github.com/iag/crm/backend/internal/models"
	"github.com/iag/crm/backend/internal/store"
)

// The discount rule prices lines from finance's items when finance answers,
// and when it does not, refuses only lines whose code the CRM's own list
// lacks.
func TestIntegration_QuotePriceListUsesFinanceProducts(t *testing.T) {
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

	up := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !up {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(`{"items":[{"id":"f1","code":"FIN-TEST-1","name":"Finance coffee","list_price":"100.00","currency":"UGX","material_class":"finished_good","status":"active"}]}`))
	}))
	defer srv.Close()
	h := &API{Repo: repo, Finance: financeclient.New(financeclient.Config{BaseURL: srv.URL}), Cfg: config.Config{FinanceBaseCurrency: "UGX"}}

	financeLine := models.QuoteLineItem{LotRef: "FIN-TEST-1", Quantity: 1, Price: 80}
	list, err := h.quotePriceList(ctx, []models.QuoteLineItem{financeLine})
	if err != nil {
		t.Fatalf("price list: %v", err)
	}
	if !models.QuoteNeedsApproval([]models.QuoteLineItem{financeLine}, "UGX", list) {
		t.Error("20% under finance's price should need approval")
	}
	// A quote in another currency is not compared with finance's UGX price.
	if models.QuoteNeedsApproval([]models.QuoteLineItem{financeLine}, "USD", list) {
		t.Error("a USD quote was compared with a UGX price")
	}

	up = false
	if _, err := h.quotePriceList(ctx, []models.QuoteLineItem{financeLine}); !errors.Is(err, errFinancePricesUnavailable) {
		t.Fatalf("finance down, finance-priced line: err = %v, want errFinancePricesUnavailable", err)
	}
	if _, err := h.quotePriceList(ctx, []models.QuoteLineItem{{Description: "Free text", Quantity: 1, Price: 5}}); err != nil {
		t.Fatalf("finance down, line with no code: %v", err)
	}
}
