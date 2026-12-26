// Package financeclient calls iag-finance for AR booking and customer statements.
package financeclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	platformserviceauth "github.com/alvor-technologies/iag-platform-go/serviceauth"
)

// ErrARItemExists means finance already has an AR item for this documentRef
// (HTTP 409). Because document_ref is unique per tenant in finance, this is the
// idempotent "already booked" outcome — callers should treat it as success.
//
// Mirrors ErrAPItemExists in project-management's client: a synchronous caller
// into the ledger needs the same retry semantics the event consumers get for
// free from idempotency on event id.
var ErrARItemExists = errors.New("ar item already exists for documentRef")

// Client posts AR open items and reads customer statements.
type Client struct {
	baseURL    string
	httpClient *http.Client
	sa         *platformserviceauth.Client
}

// Config wires the finance upstream.
type Config struct {
	BaseURL         string
	TokenURL        string
	ServiceClientID string
	ServiceSecret   string
}

// New returns a Client. When BaseURL is empty the client is disabled.
func New(cfg Config) *Client {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		return &Client{}
	}
	var sa *platformserviceauth.Client
	if cfg.ServiceSecret != "" {
		sa = platformserviceauth.NewClient(platformserviceauth.Options{
			TokenURL:     cfg.TokenURL,
			ClientID:     cfg.ServiceClientID,
			ClientSecret: cfg.ServiceSecret,
			Audience:     "iag.finance",
		})
	}
	return &Client{
		baseURL:    base,
		httpClient: &http.Client{Timeout: 12 * time.Second},
		sa:         sa,
	}
}

func (c *Client) Enabled() bool {
	return c != nil && c.baseURL != ""
}

// CreateARInput is the AR payload for a won deal or signed quote.
type CreateARInput struct {
	OrgID             string
	BillingIdentityID string
	CustomerRef       string
	DocumentRef       string
	Description       string
	Amount            string
	Currency          string
}

// CreateARItem opens an AR line in iag-finance.
func (c *Client) CreateARItem(ctx context.Context, in CreateARInput) (string, error) {
	if !c.Enabled() {
		return "", fmt.Errorf("finance client not configured")
	}
	body, _ := json.Marshal(map[string]any{
		"orgId":             strings.TrimSpace(in.OrgID),
		"billingIdentityId": strings.TrimSpace(in.BillingIdentityID),
		"customerRef":       strings.TrimSpace(in.CustomerRef),
		"documentRef":       in.DocumentRef,
		"description":       in.Description,
		"amount":            in.Amount,
		"currency":          in.Currency,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/ar/items", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if err := c.setAuth(ctx, req); err != nil {
		return "", err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusConflict {
		// Finance holds a unique index on (tenant_id, document_ref), so a second
		// attempt at the same AR item is refused rather than double-booked. That
		// makes the conflict the success case for a retry: the item exists,
		// which is what the caller wanted. Treating it as an error instead would
		// have the caller retry forever against a booking that already happened.
		return in.DocumentRef, ErrARItemExists
	}
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("finance ar %s: %s", resp.Status, strings.TrimSpace(string(raw)))
	}
	var out struct {
		DocumentRef string `json:"documentRef"`
		ID          string `json:"id"`
	}
	_ = json.Unmarshal(raw, &out)
	if out.DocumentRef != "" {
		return out.DocumentRef, nil
	}
	if out.ID != "" {
		return out.ID, nil
	}
	return in.DocumentRef, nil
}

// CustomerStatement is a lightweight AR summary for account 360.
type CustomerStatement struct {
	CustomerRef string `json:"customerRef"`
	OpenBalance string `json:"openBalance"`
	Overdue     string `json:"overdue"`
	OpenItems   int    `json:"openItems"`
	Currency    string `json:"currency"`
}

func (c *Client) CustomerStatement(ctx context.Context, customerRef string) (*CustomerStatement, error) {
	if !c.Enabled() {
		return nil, fmt.Errorf("finance client not configured")
	}
	ref := strings.TrimSpace(customerRef)
	if ref == "" {
		return nil, fmt.Errorf("customerRef required")
	}
	var out CustomerStatement
	if err := c.getJSON(ctx, "/v1/ar/customers/"+ref+"/statement", &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListInvoices reads billing invoices from iag-finance. The finance list
// endpoint wraps rows in {"items": [...]}; we return the raw rows so the CRM
// layer can surface them read-only without re-modelling finance's schema.
func (c *Client) ListInvoices(ctx context.Context, limit, offset int) ([]map[string]any, error) {
	if !c.Enabled() {
		return nil, fmt.Errorf("finance client not configured")
	}
	if limit <= 0 {
		limit = 100
	}
	var out struct {
		Items []map[string]any `json:"items"`
		Data  []map[string]any `json:"data"`
	}
	path := fmt.Sprintf("/v1/billing/invoices?limit=%d&offset=%d", limit, offset)
	if err := c.getJSON(ctx, path, &out); err != nil {
		return nil, err
	}
	if len(out.Items) > 0 {
		return out.Items, nil
	}
	return out.Data, nil
}

// Product is one of finance's stock items as the CRM sells it: the code quote
// lines carry (as lot_ref), its name and unit, and its list price.
type Product struct {
	ID          string  `json:"id"`
	Code        string  `json:"code"`
	Name        string  `json:"name"`
	Unit        string  `json:"unit,omitempty"`
	Description string  `json:"description,omitempty"`
	Price       float64 `json:"price"`
	Currency    string  `json:"currency,omitempty"`
	Status      string  `json:"status"`
	Active      bool    `json:"active"`
}

// notForSale are finance's item classes the CRM never sells. Finished goods,
// raw materials (green coffee lots are sold as well as milled) and items
// finance has not classified yet (every item copied from finance's old
// inventory list) are offered.
var notForSale = map[string]bool{"spare_part": true, "equipment": true, "consumable": true}

// productPage is how many items one read asks for (finance's cap is 1000);
// maxProductPages bounds the walk.
const (
	productPage     = 1000
	maxProductPages = 20
)

// ListProducts reads finance's stock item master (GET /v1/stock-items), which
// finance owns, and keeps the items the CRM can sell. Only active items are
// for sale; drafts and retired items come back with Active false so a quote
// that already names one still shows it. An item's price is its list price in
// the item's currency, or fallbackCurrency when finance left it blank.
func (c *Client) ListProducts(ctx context.Context, fallbackCurrency string) ([]Product, error) {
	if !c.Enabled() {
		return nil, fmt.Errorf("finance client not configured")
	}
	products := []Product{}
	for page := 0; page < maxProductPages; page++ {
		var out struct {
			Items []map[string]any `json:"items"`
		}
		path := fmt.Sprintf("/v1/stock-items?limit=%d&offset=%d", productPage, page*productPage)
		if err := c.getJSON(ctx, path, &out); err != nil {
			return nil, err
		}
		for _, it := range out.Items {
			if notForSale[strings.ToLower(anyString(it["material_class"]))] {
				continue
			}
			p := Product{
				ID:          anyString(it["id"]),
				Code:        anyString(it["code"]),
				Name:        anyString(it["name"]),
				Unit:        anyString(it["uom"]),
				Description: anyString(it["description"]),
				Price:       anyFloat(it["list_price"]),
				Currency:    strings.ToUpper(anyString(it["currency"])),
				Status:      strings.ToLower(anyString(it["status"])),
			}
			if p.Code == "" {
				continue
			}
			if p.Name == "" {
				p.Name = p.Code
			}
			if p.Currency == "" {
				p.Currency = fallbackCurrency
			}
			p.Active = p.Status == "active"
			products = append(products, p)
		}
		if len(out.Items) < productPage {
			break
		}
	}
	return products, nil
}

func anyString(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(t)
	default:
		return strings.TrimSpace(fmt.Sprint(t))
	}
}

func anyFloat(v any) float64 {
	switch t := v.(type) {
	case float64:
		return t
	case string:
		f, _ := strconv.ParseFloat(strings.TrimSpace(strings.ReplaceAll(t, ",", "")), 64)
		return f
	default:
		return 0
	}
}

// GetInvoice reads a single billing invoice by id.
func (c *Client) GetInvoice(ctx context.Context, id string) (map[string]any, error) {
	if !c.Enabled() {
		return nil, fmt.Errorf("finance client not configured")
	}
	var out map[string]any
	if err := c.getJSON(ctx, "/v1/billing/invoices/"+strings.TrimSpace(id), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) setAuth(ctx context.Context, req *http.Request) error {
	if c.sa == nil {
		return nil
	}
	tok, err := c.sa.Token(ctx)
	if err != nil {
		return fmt.Errorf("finance token: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	return nil
}

func (c *Client) getJSON(ctx context.Context, path string, dest any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if err := c.setAuth(ctx, req); err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return fmt.Errorf("finance %s: %s", resp.Status, strings.TrimSpace(string(raw)))
	}
	if dest == nil {
		return nil
	}
	return json.Unmarshal(raw, dest)
}

// ExchangeRate is units of finance's base currency per 1 unit of Currency.
type ExchangeRate struct {
	Currency string
	Rate     float64
	AsOf     string // YYYY-MM-DD
}

// ExchangeRates reads finance's rate register (GET /v1/fx/rates) and its base currency.
func (c *Client) ExchangeRates(ctx context.Context) (string, []ExchangeRate, error) {
	if !c.Enabled() {
		return "", nil, fmt.Errorf("finance client not configured")
	}
	var out struct {
		Base  string           `json:"baseCurrency"`
		Rates []map[string]any `json:"rates"`
	}
	if err := c.getJSON(ctx, "/v1/fx/rates?limit=500", &out); err != nil {
		return "", nil, err
	}
	rates := make([]ExchangeRate, 0, len(out.Rates))
	for _, r := range out.Rates {
		asOf := anyString(r["asOfDate"])
		if len(asOf) > 10 {
			asOf = asOf[:10]
		}
		rates = append(rates, ExchangeRate{Currency: anyString(r["currency"]), Rate: anyFloat(r["rate"]), AsOf: asOf})
	}
	return strings.ToUpper(strings.TrimSpace(out.Base)), rates, nil
}
