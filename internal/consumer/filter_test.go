package consumer

import (
	"context"
	"testing"

	platformevents "github.com/alvor-technologies/iag-platform-go/events"
)

type countingHandler struct{ seen []string }

func (h *countingHandler) Handle(_ context.Context, env platformevents.Envelope) error {
	h.seen = append(h.seen, env.Type)
	return nil
}

// The iag.operations consumer must hand CRM only dms.outlet.created; MES
// machine state, downtime and alerts pass by untouched.
func TestOnlyTypesPassesListedTypesOnly(t *testing.T) {
	next := &countingHandler{}
	h := OnlyTypes(next, TypeOutletCreated)
	for _, typ := range []string{"mes.machine.state", TypeOutletCreated, "dms.alert.raised", "mes.downtime.started"} {
		if err := h.Handle(context.Background(), platformevents.Envelope{Type: typ}); err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
	}
	if len(next.seen) != 1 || next.seen[0] != TypeOutletCreated {
		t.Fatalf("handled %v, want only %s", next.seen, TypeOutletCreated)
	}
}
