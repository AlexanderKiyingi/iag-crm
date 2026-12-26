package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// FormDraft is a form one person saved part-way.
type FormDraft struct {
	ID             string          `json:"id"`
	Module         string          `json:"module"`
	Entity         string          `json:"entity"`
	SourceRecordID string          `json:"sourceRecordId"`
	Title          string          `json:"title"`
	Data           json.RawMessage `json:"data"`
	CreatedAt      time.Time       `json:"createdAt"`
	UpdatedAt      time.Time       `json:"updatedAt"`
}

const (
	// MaxFormDraftBytes bounds one draft's fields.
	MaxFormDraftBytes = 256 << 10
	maxDraftsPerOwner = 200
	draftColumns      = `id::text, module, entity, source_record_id, title, data, created_at, updated_at`
)

func scanDraft(row pgx.Row) (FormDraft, error) {
	var d FormDraft
	var data []byte
	err := row.Scan(&d.ID, &d.Module, &d.Entity, &d.SourceRecordID, &d.Title, &data, &d.CreatedAt, &d.UpdatedAt)
	d.Data = data
	return d, err
}

// ListFormDrafts is one person's drafts for one form, newest first.
func (r *Repository) ListFormDrafts(ctx context.Context, owner, module, entity string) ([]FormDraft, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+draftColumns+` FROM crm_form_drafts
		WHERE owner = $1 AND module = $2 AND entity = $3
		ORDER BY updated_at DESC LIMIT $4`, owner, module, entity, maxDraftsPerOwner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []FormDraft{}
	for rows.Next() {
		d, err := scanDraft(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// SaveFormDraft creates a draft, or updates one the owner already has. An id
// that is someone else's, or gone, is pgx.ErrNoRows.
func (r *Repository) SaveFormDraft(ctx context.Context, owner string, in FormDraft) (FormDraft, error) {
	in.Module, in.Entity = strings.TrimSpace(in.Module), strings.TrimSpace(in.Entity)
	if owner == "" || in.Module == "" || in.Entity == "" {
		return FormDraft{}, fmt.Errorf("%w: module and entity are required", ErrInvalidInput)
	}
	if len(in.Data) == 0 {
		in.Data = json.RawMessage(`{}`)
	}
	if len(in.Data) > MaxFormDraftBytes {
		return FormDraft{}, fmt.Errorf("%w: this draft is too large to save", ErrInvalidInput)
	}
	var fields map[string]any
	if err := json.Unmarshal(in.Data, &fields); err != nil || fields == nil {
		return FormDraft{}, fmt.Errorf("%w: data must be an object", ErrInvalidInput)
	}
	if in.ID != "" {
		id, err := uuid.Parse(in.ID)
		if err != nil {
			return FormDraft{}, pgx.ErrNoRows
		}
		return scanDraft(r.pool.QueryRow(ctx, `UPDATE crm_form_drafts SET
			module = $3, entity = $4, source_record_id = $5, title = $6, data = $7::jsonb, updated_at = NOW()
			WHERE id = $1 AND owner = $2
			RETURNING `+draftColumns, id, owner, in.Module, in.Entity, in.SourceRecordID, in.Title, string(in.Data)))
	}
	var n int
	if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM crm_form_drafts WHERE owner = $1`, owner).Scan(&n); err != nil {
		return FormDraft{}, err
	}
	if n >= maxDraftsPerOwner {
		return FormDraft{}, fmt.Errorf("%w: you have %d saved drafts, the most allowed; delete some first", ErrInvalidInput, n)
	}
	return scanDraft(r.pool.QueryRow(ctx, `INSERT INTO crm_form_drafts
		(owner, module, entity, source_record_id, title, data)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb)
		RETURNING `+draftColumns, owner, in.Module, in.Entity, in.SourceRecordID, in.Title, string(in.Data)))
}

// DeleteFormDraft removes one of the owner's drafts.
func (r *Repository) DeleteFormDraft(ctx context.Context, owner, id string) error {
	parsed, err := uuid.Parse(id)
	if err != nil {
		return pgx.ErrNoRows
	}
	tag, err := r.pool.Exec(ctx, `DELETE FROM crm_form_drafts WHERE id = $1 AND owner = $2`, parsed, owner)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return nil
}
