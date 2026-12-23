package financeclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// CreditCheckRequest is the body of Finance's credit-check
// (POST /v1/ar/customers/{code}/credit-check).
type CreditCheckRequest struct {
	Amount   string `json:"amount"`
	Currency string `json:"currency,omitempty"`
	Source   string `json:"source"`
	OrderRef string `json:"orderRef,omitempty"`
	// RaisedBy is the person signing or winning; they can never allow it over the limit.
	RaisedBy string `json:"raisedBy,omitempty"`
}

// CreditCheckResult is the part of Finance's answer the CRM reads. A check
// does not record the order and does not use up an override.
type CreditCheckResult struct {
	Enabled    bool   `json:"enabled"`
	Allowed    bool   `json:"allowed"`
	OverLimit  bool   `json:"overLimit"`
	Overridden bool   `json:"overridden"`
	Message    string `json:"message"`
}

// CreditCheck asks Finance whether a quote or deal fits the customer's credit
// limit, honouring a per-order override. Any error (including Finance being
// down) means the answer is unknown.
func (c *Client) CreditCheck(ctx context.Context, customerCode string, in CreditCheckRequest) (CreditCheckResult, error) {
	var out CreditCheckResult
	if !c.Enabled() {
		return out, fmt.Errorf("finance client not configured")
	}
	code := strings.TrimSpace(customerCode)
	if code == "" {
		return out, fmt.Errorf("credit check: customer code required")
	}
	body, err := json.Marshal(in)
	if err != nil {
		return out, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/ar/customers/"+url.PathEscape(code)+"/credit-check", bytes.NewReader(body))
	if err != nil {
		return out, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if err := c.setAuth(ctx, req); err != nil {
		return out, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return out, fmt.Errorf("finance credit check: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return out, fmt.Errorf("finance credit check %s: %s", resp.Status, strings.TrimSpace(string(raw)))
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return CreditCheckResult{}, fmt.Errorf("finance credit check: %w", err)
	}
	return out, nil
}
