package store

import (
	"context"
	"fmt"
	"strings"
)

// auditLabelSQL reads what a person calls a record: its name, plus its code
// where it has one. Audit entries used to carry the record's uuid, which the
// Audit Log then showed to people.
var auditLabelSQL = map[string]string{
	"account":         `SELECT name, COALESCE(code, '') FROM crm_accounts WHERE id::text = $1`,
	"contact":         `SELECT name, '' FROM crm_contacts WHERE id::text = $1`,
	"lead":            `SELECT name, '' FROM crm_leads WHERE id::text = $1`,
	"deal":            `SELECT name, '' FROM crm_deals WHERE id::text = $1`,
	"quote":           `SELECT COALESCE(account_name, ''), ref FROM crm_quotes WHERE id::text = $1`,
	"ticket":          `SELECT subject, COALESCE(ref, '') FROM crm_tickets WHERE id::text = $1`,
	"activity":        `SELECT subject, '' FROM crm_activities WHERE id::text = $1`,
	"campaign":        `SELECT name, '' FROM crm_campaigns WHERE id::text = $1`,
	"commission_plan": `SELECT name, '' FROM crm_commission_plans WHERE id::text = $1`,
	"commission":      `SELECT COALESCE(deal_name, ''), '' FROM crm_commissions WHERE id::text = $1`,
	"sales_target":    `SELECT name, '' FROM crm_sales_targets WHERE id = $1`,
	"territory":       `SELECT name, '' FROM crm_territories WHERE id = $1`,
	"assignment_rule": `SELECT name, '' FROM crm_assignment_rules WHERE id = $1`,
}

// moduleRecordLabelSQL covers the generic module records (any other entity).
const moduleRecordLabelSQL = `SELECT COALESCE(name, ''), '' FROM crm_module_records WHERE id::text = $1`

// AuditLabel is the readable name of one record for an audit line, such as
// `Kampala Coffee Ltd (CUS-0012)` or `QT-0003 (Kampala Coffee Ltd)`. It never
// returns the id: a record it cannot find (already gone, or not a record id)
// comes back as "".
func (r *Repository) AuditLabel(ctx context.Context, entity, id string) string {
	id = strings.TrimSpace(id)
	if r == nil || id == "" {
		return ""
	}
	q, ok := auditLabelSQL[entity]
	if !ok {
		q = moduleRecordLabelSQL
	}
	var name, code string
	if err := r.db(ctx).QueryRow(ctx, q, id).Scan(&name, &code); err != nil {
		return ""
	}
	return joinLabel(entity, strings.TrimSpace(name), strings.TrimSpace(code))
}

// AuditLabels labels several records, skipping any it cannot find.
func (r *Repository) AuditLabels(ctx context.Context, entity string, ids []string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if l := r.AuditLabel(ctx, entity, id); l != "" {
			out = append(out, l)
		}
	}
	return out
}

func joinLabel(entity, name, code string) string {
	switch {
	case name == "" && code == "":
		return ""
	case code == "":
		return name
	case name == "":
		return code
	case entity == "quote" || entity == "ticket":
		// The number is what people quote for these; the name is context.
		return fmt.Sprintf("%s (%s)", code, name)
	default:
		return fmt.Sprintf("%s (%s)", name, code)
	}
}

// AuditDetail is the audit line for one record: `created account "Kampala
// Coffee Ltd (CUS-0012)"`. label comes from AuditLabel (or is already a human
// value such as a stage key); with no label the line names the kind only.
func AuditDetail(entityType, label, verb string) string {
	kind := strings.ReplaceAll(entityType, "_", " ")
	if entityType == "ticket" {
		kind = "case" // what the app calls them
	}
	label = strings.TrimSpace(label)
	if label == "" {
		return fmt.Sprintf("%s %s", verb, kind)
	}
	return fmt.Sprintf("%s %s %q", verb, kind, label)
}
