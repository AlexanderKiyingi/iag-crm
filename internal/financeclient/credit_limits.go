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

// StatusError is a refusal from Finance, carrying its status and its words.
type StatusError struct {
	Status  int
	Message string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("finance %d: %s", e.Status, e.Message)
}

// plainMessage pulls the sentence out of Finance's {"error": "..."} body.
func plainMessage(raw []byte) string {
	var b struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &b) == nil {
		if b.Error != "" {
			return b.Error
		}
		if b.Message != "" {
			return b.Message
		}
	}
	return strings.TrimSpace(string(raw))
}

// CreditLimit is a customer's limit in force. Limit is a decimal string.
type CreditLimit struct {
	Limit      *string `json:"limit"`
	Currency   string  `json:"currency"`
	ReviewDate *string `json:"reviewDate,omitempty"`
	RiskClass  string  `json:"riskClass,omitempty"`
	SetBy      string  `json:"setBy,omitempty"`
}

// CreditLimitView is Finance's GET /v1/ar/customers/{code}/credit-limit.
type CreditLimitView struct {
	CustomerCode string       `json:"customerCode"`
	CustomerName string       `json:"customerName"`
	Limit        *CreditLimit `json:"limit"`
}

// CreditExposure is the part of Finance's exposure answer the CRM shows.
type CreditExposure struct {
	HasLimit  bool    `json:"hasLimit"`
	Exposure  string  `json:"exposure"`
	Available *string `json:"available"`
	OverLimit bool    `json:"overLimit"`
}

func (c *Client) getCustomer(ctx context.Context, code, suffix string, dest any) error {
	if !c.Enabled() {
		return fmt.Errorf("finance client not configured")
	}
	code = strings.TrimSpace(code)
	if code == "" {
		return fmt.Errorf("customer code required")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/ar/customers/"+url.PathEscape(code)+suffix, nil)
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
		return &StatusError{Status: resp.StatusCode, Message: plainMessage(raw)}
	}
	return json.Unmarshal(raw, dest)
}

// GetCreditLimit reads the customer's limit with the CRM's service login.
func (c *Client) GetCreditLimit(ctx context.Context, code string) (CreditLimitView, error) {
	var out CreditLimitView
	err := c.getCustomer(ctx, code, "/credit-limit", &out)
	return out, err
}

// GetCreditExposure reads where the customer stands against the limit.
func (c *Client) GetCreditExposure(ctx context.Context, code string) (CreditExposure, error) {
	var out CreditExposure
	err := c.getCustomer(ctx, code, "/exposure", &out)
	return out, err
}

// LimitSuggestion is one old CRM limit offered to Finance.
type LimitSuggestion struct {
	CustomerCode string `json:"customerCode"`
	Amount       string `json:"amount"`
	Currency     string `json:"currency"`
	SourceRef    string `json:"sourceRef"`
	Note         string `json:"note"`
}

// SuggestionResult is Finance's answer for one batch.
type SuggestionResult struct {
	Created          int      `json:"created"`
	Skipped          int      `json:"skipped"`
	UnknownCustomers []string `json:"unknownCustomers"`
}

// SuggestLimits sends one batch (Finance takes up to MaxSuggestionBatch) to
// POST /v1/ar/credit-limit-suggestions. Finance is idempotent per
// (source, sourceRef, amount), so a batch can be sent again.
func (c *Client) SuggestLimits(ctx context.Context, batch []LimitSuggestion) (SuggestionResult, error) {
	var out SuggestionResult
	if !c.Enabled() {
		return out, fmt.Errorf("finance client not configured")
	}
	body, err := json.Marshal(map[string]any{"suggestions": batch, "source": "crm"})
	if err != nil {
		return out, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/ar/credit-limit-suggestions", bytes.NewReader(body))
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
		return out, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return out, &StatusError{Status: resp.StatusCode, Message: plainMessage(raw)}
	}
	return out, json.Unmarshal(raw, &out)
}

// MaxSuggestionBatch is Finance's cap on suggestions per call.
const MaxSuggestionBatch = 500
