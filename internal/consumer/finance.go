package consumer

import (
	"context"
	"log/slog"

	platformevents "github.com/alvor-technologies/iag-platform-go/events"

	"github.com/iag/crm/backend/internal/store"
)

// FinanceTopic is where Finance publishes customer credit-hold events.
const FinanceTopic = "iag.finance"

// FinanceHandler keeps Finance's customer credit holds, so quotes and deals
// for a held customer can be refused (FINANCE_CREDIT_HOLD_ENABLED).
type FinanceHandler struct {
	Repo *store.Repository
}

// Handle implements platformevents.Handler. Only the two credit events matter.
func (h *FinanceHandler) Handle(ctx context.Context, env platformevents.Envelope) error {
	if env.Type != store.CreditHoldType && env.Type != store.CreditReleasedType {
		return nil
	}
	changed, err := h.Repo.ApplyFinanceCreditEvent(ctx, env.ID, env.Type, env.Data)
	if err != nil {
		return err
	}
	if changed {
		slog.Info("crm: finance credit hold event applied", "type", env.Type, "id", env.ID)
	}
	return nil
}
