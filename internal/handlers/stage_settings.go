package handlers

import (
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/alvor-technologies/iag-platform-go/apierr"
	"github.com/iag/crm/backend/internal/store"
)

// ListPipelineStages is GET /pipeline-stages: every stage in board order with
// its label and the probability a deal takes on entering it.
func (h *API) ListPipelineStages(c *gin.Context) {
	items, err := h.Repo.StageSettings(c.Request.Context())
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "list pipeline stages failed")
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

// PutPipelineStage is PUT /pipeline-stages/:stage {label?, probability?}.
// Only the open stages change; won and lost answer 409. Deals already in the
// stage keep their probability.
func (h *API) PutPipelineStage(c *gin.Context) {
	var in store.StageSettingInput
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body: label must be text and probability a whole number")
		return
	}
	stage := strings.ToLower(strings.TrimSpace(c.Param("stage")))
	item, err := h.Repo.SetStageSetting(c.Request.Context(), stage, in, callerEmail(c))
	if !h.stageSettingWritten(c, err, "update pipeline stage failed") {
		return
	}
	h.recordAudit(c, "PipelineStageUpdated", store.AuditDetail("pipeline_stage", stage, "updated"))
	c.JSON(http.StatusOK, item)
}

// ResetPipelineStage is DELETE /pipeline-stages/:stage: back to the built-in
// label and probability.
func (h *API) ResetPipelineStage(c *gin.Context) {
	stage := strings.ToLower(strings.TrimSpace(c.Param("stage")))
	item, err := h.Repo.ResetStageSetting(c.Request.Context(), stage)
	if !h.stageSettingWritten(c, err, "reset pipeline stage failed") {
		return
	}
	h.recordAudit(c, "PipelineStageReset", store.AuditDetail("pipeline_stage", stage, "reset"))
	c.JSON(http.StatusOK, item)
}

func (h *API) stageSettingWritten(c *gin.Context, err error, failed string) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, store.ErrStageNotEditable):
		apierr.JSONStatus(c, http.StatusConflict, "only the open stages (lead, qualified, proposal, negotiation) can be changed; won is always 100% and lost 0%")
	case errors.Is(err, store.ErrInvalidInput):
		badRequest(c, strings.TrimPrefix(err.Error(), store.ErrInvalidInput.Error()+": "))
	default:
		apierr.JSONStatus(c, http.StatusInternalServerError, failed)
	}
	return false
}
