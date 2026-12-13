package store

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// GetGenericRow fetches a marketing/bridge row by id.
func (r *Repository) GetGenericRow(ctx context.Context, table, cols, id string) (map[string]any, error) {
	q := fmt.Sprintf(`
		SELECT row_to_json(x)::text FROM (
			SELECT id, %s, created_at, updated_at FROM %s WHERE id = $1
		) x`, cols, table)
	var raw string
	if err := r.db(ctx).QueryRow(ctx, q, id).Scan(&raw); err != nil {
		return nil, err
	}
	var row map[string]any
	if err := json.Unmarshal([]byte(raw), &row); err != nil {
		return nil, err
	}
	return row, nil
}

// DeleteGenericRow removes a marketing table row.
func (r *Repository) DeleteGenericRow(ctx context.Context, table, id string) error {
	tag, err := r.db(ctx).Exec(ctx, fmt.Sprintf("DELETE FROM %s WHERE id = $1", table), id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return nil
}

// FieldKind says how PatchRow coerces a body value before binding it.
type FieldKind int

const (
	FieldText        FieldKind = iota // string; NOT NULL text columns, so null is refused
	FieldTags                         // string, or an array of strings joined with ", "
	FieldInt                          // whole number
	FieldNum                          // number, null allowed (nullable numeric columns)
	FieldNumRequired                  // number, null refused (NOT NULL numeric columns)
	FieldDate                         // "YYYY-MM-DD" (or RFC 3339, date part kept); null/"" clears
	FieldJSONMerge                    // object merged into a jsonb column: {"email": 5} keeps the other keys
)

// PatchField maps a body key to a column.
type PatchField struct {
	Key  string
	Col  string
	Kind FieldKind
}

// PatchRow updates the fields present in patch and returns the row read back
// with returnCols. It replaced PatchGenericRow for the marketing registers:
//
//   - Values are type-checked here, so a wrong type is ErrInvalidInput (400)
//     with the field named, not a driver encode error surfacing as a bare 500.
//   - An unknown id is pgx.ErrNoRows even when the body changes nothing (the
//     no-op path used to return whatever GetGenericRow said, and the write path
//     reported every failure as 500).
//   - The row comes back with the same columns GET returns; PatchGenericRow
//     echoed only the patchable ones, so an edit form re-rendered from the
//     response lost the read-only fields.
func (r *Repository) PatchRow(ctx context.Context, table, id string, patch map[string]any, fields []PatchField, returnCols string) (map[string]any, error) {
	sets := []string{"updated_at = NOW()"}
	args := []any{id}
	i := 2
	for _, f := range fields {
		raw, ok := patch[f.Key]
		if !ok {
			continue
		}
		v, err := coerceField(f, raw)
		if err != nil {
			return nil, err
		}
		if f.Kind == FieldJSONMerge {
			sets = append(sets, fmt.Sprintf("%s = COALESCE(%s, '{}'::jsonb) || $%d::jsonb", f.Col, f.Col, i))
		} else {
			sets = append(sets, fmt.Sprintf("%s = $%d", f.Col, i))
		}
		args = append(args, v)
		i++
	}
	if len(sets) > 1 {
		tag, err := r.db(ctx).Exec(ctx, fmt.Sprintf("UPDATE %s SET %s WHERE id = $1", table, stringsJoin(sets, ", ")), args...)
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() == 0 {
			return nil, pgx.ErrNoRows
		}
	}
	return r.GetGenericRow(ctx, table, returnCols, id)
}

func invalidField(key, msg string) error {
	return fmt.Errorf("%w: %s %s", ErrInvalidInput, key, msg)
}

func coerceField(f PatchField, raw any) (any, error) {
	switch f.Kind {
	case FieldText:
		s, ok := raw.(string)
		if !ok {
			return nil, invalidField(f.Key, "must be a string")
		}
		return s, nil
	case FieldTags:
		s, ok := tagsValue(raw)
		if !ok {
			return nil, invalidField(f.Key, "must be a string or a list of strings")
		}
		return s, nil
	case FieldInt:
		n, ok := raw.(float64)
		if !ok || n != float64(int64(n)) {
			return nil, invalidField(f.Key, "must be a whole number")
		}
		if n < 0 {
			return nil, invalidField(f.Key, "must not be negative")
		}
		return int64(n), nil
	case FieldNum, FieldNumRequired:
		if raw == nil {
			if f.Kind == FieldNumRequired {
				return nil, invalidField(f.Key, "must be a number")
			}
			return nil, nil
		}
		n, ok := raw.(float64)
		if !ok {
			return nil, invalidField(f.Key, "must be a number")
		}
		if n < 0 {
			return nil, invalidField(f.Key, "must not be negative")
		}
		return n, nil
	case FieldDate:
		if raw == nil {
			return nil, nil
		}
		s, ok := raw.(string)
		if !ok {
			return nil, invalidField(f.Key, "must be a date (YYYY-MM-DD)")
		}
		return parseDateField(f.Key, s)
	case FieldJSONMerge:
		obj, ok := raw.(map[string]any)
		if !ok {
			return nil, invalidField(f.Key, "must be an object")
		}
		for k, v := range obj {
			n, ok := v.(float64)
			if !ok || n < 0 {
				return nil, invalidField(f.Key+"."+k, "must be a non-negative number")
			}
		}
		b, _ := json.Marshal(obj)
		return string(b), nil
	}
	return nil, invalidField(f.Key, "is not supported")
}

// tagsValue accepts the comma-separated string the column stores, or a JSON
// array of strings (what a tag picker naturally sends), joined with ", ".
func tagsValue(raw any) (string, bool) {
	switch v := raw.(type) {
	case string:
		return v, true
	case []any:
		parts := make([]string, 0, len(v))
		for _, x := range v {
			s, ok := x.(string)
			if !ok {
				return "", false
			}
			if s = strings.TrimSpace(s); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, ", "), true
	}
	return "", false
}

func parseDateField(key, s string) (any, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	if len(s) >= 10 {
		if t, err := time.Parse("2006-01-02", s[:10]); err == nil {
			return t.Format("2006-01-02"), nil
		}
	}
	return nil, invalidField(key, "must be a date (YYYY-MM-DD)")
}

// quarterPattern is the two quarter shapes finance's marketing-budget consumer
// parses into three budget months (2027-Q1, Q1 2027 and their -, / and space
// variants). Anything else is silently dropped by finance on publish, so it is
// refused here instead. Mirrors QUARTER_PATTERN in the CRM frontend.
var quarterPattern = regexp.MustCompile(`(?i)^(\d{4}\s*[-/ ]?\s*Q[1-4]|Q[1-4]\s*[-/ ]?\s*\d{4})$`)

// ValidQuarter reports whether q is a quarter finance can plan against.
func ValidQuarter(q string) bool { return quarterPattern.MatchString(strings.TrimSpace(q)) }
