package financeclient

import (
	"context"
	"fmt"
	"strings"
)

// Customer is one of finance's customers, which finance owns.
type Customer struct {
	Code     string `json:"code"`
	Name     string `json:"name"`
	Currency string `json:"currency,omitempty"`
	Email    string `json:"email,omitempty"`
	Phone    string `json:"phone,omitempty"`
}

// ListCustomers reads finance's active customers (GET /v1/customers, not
// paged) with the CRM's service login.
func (c *Client) ListCustomers(ctx context.Context) ([]Customer, error) {
	if !c.Enabled() {
		return nil, fmt.Errorf("finance client not configured")
	}
	var out struct {
		Items []Customer `json:"items"`
	}
	if err := c.getJSON(ctx, "/v1/customers", &out); err != nil {
		return nil, err
	}
	customers := make([]Customer, 0, len(out.Items))
	for _, cu := range out.Items {
		if cu.Code = strings.TrimSpace(cu.Code); cu.Code != "" {
			customers = append(customers, cu)
		}
	}
	return customers, nil
}
