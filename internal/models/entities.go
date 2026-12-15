package models

import (
	"encoding/json"
	"time"
)

const (
	DealStageLead        = "lead"
	DealStageQualified   = "qualified"
	DealStageProposal    = "proposal"
	DealStageNegotiation = "negotiation"
	DealStageWon         = "won"
	DealStageLost        = "lost"

	AccountStatusActive  = "active"
	AccountStatusNurture = "nurture"
	AccountStatusRisk    = "risk"
	// AccountStatusInactive is what a customer that has traded becomes in
	// place of a delete (deals, outlets and DMS keep pointing at it).
	AccountStatusInactive = "inactive"
)

var DealStages = []string{
	DealStageLead,
	DealStageQualified,
	DealStageProposal,
	DealStageNegotiation,
	DealStageWon,
	DealStageLost,
}

type Account struct {
	ID                 string    `json:"id"`
	// Code is the human-readable party code (CUS-0001), distinct from the uuid id.
	Code               string    `json:"code,omitempty"`
	// Ref is the link number (ACCT-0001), for accounts with no party code.
	Ref                string    `json:"ref,omitempty"`
	Name               string    `json:"name"`
	Type               string    `json:"type"`
	Country            string    `json:"country"`
	Segment            string    `json:"segment"`
	Owner              string    `json:"owner"`
	Value              string    `json:"value"`
	Health             int       `json:"health"`
	Status             string    `json:"status"`
	Bridged            bool      `json:"bridged"`
	LastTouch          string    `json:"last_touch"`
	Email              string    `json:"email,omitempty"`
	Phone              string    `json:"phone,omitempty"`
	Address            string    `json:"address,omitempty"`
	Currency           string    `json:"currency,omitempty"`
	CreditLimit        float64   `json:"credit_limit"`
	// Outlet / site coordinates for the CRM customer form (migration 0014).
	Latitude           *float64  `json:"latitude,omitempty"`
	Longitude          *float64  `json:"longitude,omitempty"`
	DmsRef             string    `json:"dms_ref,omitempty"`
	BillingOrgID       string    `json:"billing_org_id,omitempty"`
	BillingIdentityID  string    `json:"billing_identity_id,omitempty"`
	FinanceCustomerRef string    `json:"finance_customer_ref,omitempty"`
	// Attrs carries custom field values (Settings → Sales setup), as on deals,
	// contacts and leads. Migration 0026.
	Attrs              map[string]any `json:"attrs"`
	LastTouchAt        time.Time      `json:"last_touch_at"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

type Contact struct {
	ID        string `json:"id"`
	// Code is the number people see and links carry; the id stays the key.
	Code string `json:"code,omitempty"`
	AccountID string `json:"account_id,omitempty"`
	Account   string `json:"account"`
	Name      string `json:"name"`
	Title     string `json:"title"`
	Email     string `json:"email"`
	Phone     string `json:"phone"`
	Owner     string `json:"owner"`
	BuyerRole string `json:"buyer_role,omitempty"`
	Primary   bool   `json:"primary"`
	// Status is active/inactive (ContactStatuses). Promoted out of attrs by
	// 0013: an inactive contact must be skipped by journey enrolment and the
	// lookups, and neither can read attrs.
	Status string `json:"status"`
	// Attrs is free-form overflow for client fields this service has no promoted
	// column for. See db/migrations/0008_entity_attrs.sql.
	Attrs     map[string]any `json:"attrs,omitempty"`
	CreatedAt time.Time      `json:"created_at"`
	UpdatedAt time.Time      `json:"updated_at"`
}

type Lead struct {
	ID      string `json:"id"`
	// Code is the number people see and links carry; the id stays the key.
	Code string `json:"code,omitempty"`
	Name    string `json:"name"`
	Company string `json:"company"`
	Email   string `json:"email"`
	Phone   string `json:"phone"`
	Source  string `json:"source"`
	Segment string `json:"segment"`
	Region  string `json:"region,omitempty"`
	Score   int    `json:"score"`
	Status  string `json:"status"`
	Owner   string `json:"owner"`
	Notes   string `json:"notes,omitempty"`
	// AccountID / Account link a lead to the company it belongs to, resolved from
	// a free-text name on write exactly as deals, contacts, activities and
	// tickets already are. Leads were the one entity with no link at all, so a
	// lead never appeared on the 360 of the account it was about.
	AccountID string `json:"account_id,omitempty"`
	Account   string `json:"account,omitempty"`
	// Promoted out of attrs by 0012: "which leads are worth chasing this week" is
	// the question a lead list exists to answer, and neither value was reachable
	// from a query while it lived in JSONB.
	NextFollowUpAt *time.Time `json:"next_follow_up_at,omitempty"`
	EstimatedValue *float64   `json:"estimated_value,omitempty"`
	Currency       string     `json:"currency,omitempty"`
	// Attrs is free-form overflow for client fields this service has no promoted
	// column for. See db/migrations/0008_entity_attrs.sql.
	Attrs     map[string]any `json:"attrs,omitempty"`
	CreatedAt time.Time      `json:"created_at"`
	UpdatedAt time.Time      `json:"updated_at"`
}

type Deal struct {
	ID            string     `json:"id"`
	// Code is the number people see and links carry; the id stays the key.
	Code string `json:"code,omitempty"`
	Name          string     `json:"name"`
	AccountID     string     `json:"account_id,omitempty"`
	Account       string     `json:"account"`
	Stage         string     `json:"stage"`
	Probability   int        `json:"probability"`
	Owner         string     `json:"owner"`
	Currency      string     `json:"currency"`
	Amount        float64    `json:"amount"`
	AmountDisplay string     `json:"amount_display"`
	Description   string     `json:"description,omitempty"`
	Source        string     `json:"source,omitempty"`
	DmsLinked     bool       `json:"dms_linked"`
	CloseDate     *time.Time `json:"close_date,omitempty"`
	Notes         string     `json:"notes,omitempty"`
	FinanceARRef  string     `json:"finance_ar_ref"` // always sent; "" until a receivable is booked
	AgeDays       int        `json:"age_days,omitempty"`
	// Workspace fields (db/migrations/0023_deal_fields_history.sql). Always
	// serialised, null when unset, so the client can tell "empty" from "absent".
	NextStep    *string `json:"next_step"`
	NextStepDue *string `json:"next_step_due"` // YYYY-MM-DD
	// ForecastCategory is the effective category: the user's choice when
	// ForecastCategorySet, otherwise derived from stage and probability.
	ForecastCategory    string         `json:"forecast_category"`
	ForecastCategorySet bool           `json:"forecast_category_set"`
	LostReason          *string        `json:"lost_reason"`
	WonAt               *time.Time     `json:"won_at"`
	LostAt              *time.Time     `json:"lost_at"`
	ClosedAt            *time.Time     `json:"closed_at"` // won_at, else lost_at
	LineItems           []DealLineItem `json:"line_items"`
	// Attrs is free-form overflow for client fields this service has no promoted
	// column for. See db/migrations/0008_entity_attrs.sql.
	Attrs     map[string]any `json:"attrs,omitempty"`
	CreatedAt time.Time      `json:"created_at"`
	UpdatedAt time.Time      `json:"updated_at"`
}

// Forecast categories for Deal.ForecastCategory.
const (
	ForecastPipeline = "pipeline"
	ForecastBestCase = "best_case"
	ForecastCommit   = "commit"
	ForecastClosed   = "closed"
	ForecastOmitted  = "omitted"
)

var ForecastCategories = []string{ForecastPipeline, ForecastBestCase, ForecastCommit, ForecastClosed, ForecastOmitted}

// DealLineItem is one product line on a deal. Total is computed by the server:
// quantity × unit_price × (1 − discount_pct/100), rounded to 2 dp.
type DealLineItem struct {
	ID          string  `json:"id"`
	Product     string  `json:"product"`
	Description string  `json:"description"`
	Quantity    float64 `json:"quantity"`
	UnitPrice   float64 `json:"unit_price"`
	DiscountPct float64 `json:"discount_pct"`
	TermMonths  *int    `json:"term_months"`
	Total       float64 `json:"total"`
}

// DealHistoryEntry is one changed field of one deal write.
type DealHistoryEntry struct {
	ChangedAt time.Time `json:"changed_at"`
	ChangedBy string    `json:"changed_by"`
	Field     string    `json:"field"`
	From      any       `json:"from"`
	To        any       `json:"to"`
}

type QuoteLineItem struct {
	Description string  `json:"description,omitempty"`
	LotRef      string  `json:"lot_ref,omitempty"`
	Quantity    int     `json:"quantity"`
	Unit        string  `json:"unit,omitempty"`
	Price       float64 `json:"price,omitempty"`
}

// QuoteLinesTotal sums quantity × price across line items.
func QuoteLinesTotal(items []QuoteLineItem) float64 {
	var sum float64
	for _, it := range items {
		qty := it.Quantity
		if qty <= 0 {
			qty = 1
		}
		sum += float64(qty) * it.Price
	}
	return sum
}

type Quote struct {
	ID           string          `json:"id"`
	Ref          string          `json:"ref"`
	AccountID    string          `json:"account_id,omitempty"`
	Account      string          `json:"account"`
	DealID       string          `json:"deal_id,omitempty"`
	DealName     string          `json:"deal_name,omitempty"`
	DealCode     string          `json:"deal_code,omitempty"`
	Template     string          `json:"template"`
	Currency     string          `json:"currency"`
	Incoterms    string          `json:"incoterms"`
	PaymentTerms string          `json:"payment_terms"`
	ValidUntil   *time.Time      `json:"valid_until,omitempty"`
	Total        float64         `json:"total"`
	Status       string          `json:"status"`
	Version      int             `json:"version"`
	Owner        string          `json:"owner"`
	LineItems    []QuoteLineItem `json:"line_items"`
	FinanceARRef string          `json:"finance_ar_ref,omitempty"`
	ContractRef  string          `json:"contract_ref,omitempty"`
	CreatedAt    time.Time       `json:"created_at"`
	UpdatedAt    time.Time       `json:"updated_at"`
}

type Activity struct {
	ID         string    `json:"id"`
	// Code is the number people see and links carry; the id stays the key.
	Code string `json:"code,omitempty"`
	Type       string    `json:"type"`
	Subject    string    `json:"subject"`
	Body       string    `json:"body,omitempty"`
	AccountID  string    `json:"account_id,omitempty"`
	Account    string    `json:"account,omitempty"`
	ContactID  string    `json:"contact_id,omitempty"`
	DealID     string    `json:"deal_id,omitempty"`
	// Names for the two ids above, filled on read. The record clients hold
	// one string per field, so they need the name to show and send back.
	ContactName string `json:"contact_name,omitempty"`
	DealName    string `json:"deal_name,omitempty"`
	OutletRef  string    `json:"outlet_ref,omitempty"`
	Owner      string    `json:"owner"`
	OccurredAt time.Time `json:"occurred_at"`
	// DueAt and Status turn a logged interaction into a chaseable follow-up.
	DueAt  *time.Time `json:"due_at,omitempty"`
	Status string     `json:"status,omitempty"`
	// Attrs is free-form overflow for client fields this service has no promoted
	// column for. See db/migrations/0008_entity_attrs.sql.
	Attrs     map[string]any `json:"attrs,omitempty"`
	CreatedAt time.Time      `json:"created_at"`
}

type Ticket struct {
	ID          string     `json:"id"`
	// Ref is the case number people see (CASE-0001), never the uuid.
	Ref         string     `json:"ref"`
	AccountID   string     `json:"account_id,omitempty"`
	Account     string     `json:"account"`
	ContactID   string     `json:"contact_id,omitempty"`
	ContactName string     `json:"contact_name,omitempty"`
	DealName    string     `json:"deal_name,omitempty"`
	OutletRef   string     `json:"outlet_ref,omitempty"`
	DealID      string     `json:"deal_id,omitempty"`
	Subject     string     `json:"subject"`
	Type        string     `json:"type"`
	Priority    string     `json:"priority"`
	Channel     string     `json:"channel,omitempty"`
	Status      string     `json:"status"`
	Owner       string     `json:"owner"`
	Description string     `json:"description,omitempty"`
	DmsClaimRef string     `json:"dms_claim_ref,omitempty"`
	// OccurredAt is when the incident happened, which is not when the row was
	// written: a complaint logged on Monday about Friday's delivery was being
	// recorded as Monday's. created_at is the audit trail, this is the fact.
	OccurredAt *time.Time `json:"occurred_at,omitempty"`
	SlaDueAt   *time.Time `json:"sla_due_at,omitempty"`
	ResolvedAt  *time.Time `json:"resolved_at,omitempty"`
	Resolution  string     `json:"resolution,omitempty"`
	// Attrs is free-form overflow for client fields this service has no promoted
	// column for. See db/migrations/0008_entity_attrs.sql.
	Attrs     map[string]any `json:"attrs,omitempty"`
	CreatedAt time.Time      `json:"created_at"`
	UpdatedAt time.Time      `json:"updated_at"`
}

type Campaign struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Type      string     `json:"type"`
	Audience  string     `json:"audience"`
	SegmentID string     `json:"segment_id,omitempty"`
	StartsOn  *time.Time `json:"starts_on,omitempty"`
	EndsOn    *time.Time `json:"ends_on,omitempty"`
	BudgetUSD float64    `json:"budget_usd,omitempty"`
	Owner     string     `json:"owner"`
	Goal      string     `json:"goal,omitempty"`
	Status    string     `json:"status"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
}

type Notification struct {
	Kind  string `json:"kind"`
	Icon  string `json:"icon"`
	Title string `json:"title"`
	Body  string `json:"body"`
	Time  string `json:"time"`
	Go    string `json:"go"`
}

// PipelineColumn is one board column. Count, Amount and WeightedSum are over
// every deal in the stage; Deals holds at most the board cap, Shown is
// len(Deals), and Truncated is true when Count > Shown.
type PipelineColumn struct {
	Stage       string  `json:"stage"`
	Label       string  `json:"label"`
	Count       int     `json:"count"`
	Amount      float64 `json:"amount"`
	WeightedSum float64 `json:"weighted_sum"`
	Shown       int     `json:"shown"`
	Truncated   bool    `json:"truncated"`
	Deals       []Deal  `json:"deals"`
}

type RangeMetrics struct {
	Label         string   `json:"label"`
	Pipeline      string   `json:"pipeline"`
	PipelineDelta string   `json:"pipeline_delta"`
	Outlets       string   `json:"outlets"`
	WinRate       string   `json:"win_rate"`
	Cycle         string   `json:"cycle"`
	NRR           string   `json:"nrr"`
	Series        []int    `json:"series"`
	XLabels       []string `json:"x_labels"`
}

type Bootstrap struct {
	Service    string            `json:"service"`
	Role       string            `json:"role"`
	RoleLabel  string            `json:"role_label"`
	Pages      []string          `json:"pages"`
	Modals     []string          `json:"modals"`
	PageTitles map[string]string `json:"page_titles"`
	SyncStatus string            `json:"sync_status"`
}

type ListMeta struct {
	Total  int `json:"total"`
	Limit  int `json:"limit"`
	Offset int `json:"offset"`
}

type Paginated[T any] struct {
	Data []T      `json:"data"`
	Meta ListMeta `json:"meta"`
}

type AuditEntry struct {
	ID       string    `json:"id"`
	LoggedAt time.Time `json:"logged_at"`
	UserName string    `json:"user_name"`
	Action   string    `json:"action"`
	Detail   string    `json:"detail"`
}

type PermissionCheckInput struct {
	Keys []string `json:"keys"`
}

type PermissionCheckResult struct {
	Allowed map[string]bool `json:"allowed"`
}

type PermissionContext struct {
	Role           string   `json:"role"`
	Email          string   `json:"email"`
	Name           string   `json:"name"`
	Permissions    []string `json:"permissions"`
	CanMutate      bool     `json:"canMutate"`
	CanManageAdmin bool     `json:"canManageAdmin"`
	IsStaff        bool     `json:"isStaff"`
}

func RawJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}
