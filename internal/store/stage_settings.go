package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/iag/crm/backend/internal/models"
)

// StageSetting is one pipeline stage as Settings → Sales setup shows it.
// Editable is false for won and lost, whose probabilities (100 and 0) the
// forecast and the commission rules depend on.
type StageSetting struct {
	Stage       string `json:"stage"`
	Label       string `json:"label"`
	Probability int    `json:"probability"`
	Open        bool   `json:"open"`
	Editable    bool   `json:"editable"`
	// Custom is true when an administrator changed the built-in label or
	// probability.
	Custom bool `json:"custom"`
}

// builtinStages are the defaults that apply where crm_stage_settings has no
// row, in board order.
var builtinStages = []StageSetting{
	{Stage: models.DealStageLead, Label: "Lead", Probability: 18, Open: true, Editable: true},
	{Stage: models.DealStageQualified, Label: "Qualified", Probability: 38, Open: true, Editable: true},
	{Stage: models.DealStageProposal, Label: "Proposal", Probability: 58, Open: true, Editable: true},
	{Stage: models.DealStageNegotiation, Label: "Negotiation", Probability: 75, Open: true, Editable: true},
	{Stage: models.DealStageWon, Label: "Won", Probability: 100},
	{Stage: models.DealStageLost, Label: "Lost", Probability: 0},
}

// ErrStageNotEditable is a change to won, lost or an unknown stage.
var ErrStageNotEditable = errors.New("stage is not editable")

// StageSettings returns every stage with its label and default probability,
// administrator changes applied.
func (r *Repository) StageSettings(ctx context.Context) ([]StageSetting, error) {
	out := append([]StageSetting(nil), builtinStages...)
	rows, err := r.db(ctx).Query(ctx, `SELECT stage, label, probability FROM crm_stage_settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var stage, label string
		var prob int
		if err := rows.Scan(&stage, &label, &prob); err != nil {
			return nil, err
		}
		for i := range out {
			if out[i].Stage != stage || !out[i].Editable {
				continue
			}
			if strings.TrimSpace(label) != "" && label != out[i].Label {
				out[i].Label, out[i].Custom = label, true
			}
			if prob != out[i].Probability {
				out[i].Probability, out[i].Custom = prob, true
			}
		}
	}
	return out, rows.Err()
}

// stageSettingMap indexes StageSettings by stage.
func (r *Repository) stageSettingMap(ctx context.Context) (map[string]StageSetting, error) {
	list, err := r.StageSettings(ctx)
	if err != nil {
		return nil, err
	}
	m := make(map[string]StageSetting, len(list))
	for _, s := range list {
		m[s.Stage] = s
	}
	return m, nil
}

// stageProbability is the probability a deal takes on entering `stage`.
func (r *Repository) stageProbability(ctx context.Context, stage string) (int, error) {
	m, err := r.stageSettingMap(ctx)
	if err != nil {
		return 0, err
	}
	if s, ok := m[stage]; ok {
		return s.Probability, nil
	}
	return stageDefaultProbability(stage), nil
}

// StageSettingInput is a sparse change: nil leaves the value as it is.
type StageSettingInput struct {
	Label       *string `json:"label"`
	Probability *int    `json:"probability"`
}

// SetStageSetting changes an open stage's label and/or default probability.
// Deals already in the stage keep their probability; the new default applies
// to the next deal that moves into it.
func (r *Repository) SetStageSetting(ctx context.Context, stage string, in StageSettingInput, by string) (StageSetting, error) {
	m, err := r.stageSettingMap(ctx)
	if err != nil {
		return StageSetting{}, err
	}
	cur, ok := m[stage]
	if !ok || !cur.Editable {
		return StageSetting{}, ErrStageNotEditable
	}
	label, prob := cur.Label, cur.Probability
	if in.Label != nil {
		label = strings.TrimSpace(*in.Label)
	}
	if in.Probability != nil {
		prob = *in.Probability
	}
	if label == "" || len(label) > 40 {
		return StageSetting{}, fmt.Errorf("%w: label must be 1 to 40 characters", ErrInvalidInput)
	}
	if prob < 0 || prob > 100 {
		return StageSetting{}, fmt.Errorf("%w: probability must be 0 to 100", ErrInvalidInput)
	}
	if _, err := r.db(ctx).Exec(ctx, `
		INSERT INTO crm_stage_settings (stage, label, probability, updated_by, updated_at)
		VALUES ($1, $2, $3, $4, NOW())
		ON CONFLICT (stage) DO UPDATE
		SET label = EXCLUDED.label, probability = EXCLUDED.probability,
		    updated_by = EXCLUDED.updated_by, updated_at = NOW()
	`, stage, label, prob, by); err != nil {
		return StageSetting{}, err
	}
	m, err = r.stageSettingMap(ctx)
	if err != nil {
		return StageSetting{}, err
	}
	return m[stage], nil
}

// ResetStageSetting puts a stage back on its built-in label and probability.
func (r *Repository) ResetStageSetting(ctx context.Context, stage string) (StageSetting, error) {
	m, err := r.stageSettingMap(ctx)
	if err != nil {
		return StageSetting{}, err
	}
	if cur, ok := m[stage]; !ok || !cur.Editable {
		return StageSetting{}, ErrStageNotEditable
	}
	if _, err := r.db(ctx).Exec(ctx, `DELETE FROM crm_stage_settings WHERE stage = $1`, stage); err != nil {
		return StageSetting{}, err
	}
	for _, s := range builtinStages {
		if s.Stage == stage {
			return s, nil
		}
	}
	return StageSetting{}, ErrStageNotEditable
}
