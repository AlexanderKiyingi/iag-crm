package models

import (
	"encoding/json"
	"strings"
	"testing"
)

// An empty or missing custom-field map must still be sent, as {}.
func TestAttrsAlwaysObject(t *testing.T) {
	for name, v := range map[string]any{
		"contact": Contact{}, "lead": Lead{}, "deal": Deal{}, "activity": Activity{}, "ticket": Ticket{}, "account": Account{},
		"empty contact": Contact{Attrs: Attrs{}},
	} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), `"attrs":{}`) {
			t.Errorf("%s: attrs not {}: %s", name, b)
		}
	}
	b, _ := json.Marshal(Lead{Attrs: Attrs{"k": "v"}})
	if !strings.Contains(string(b), `"attrs":{"k":"v"}`) {
		t.Errorf("filled: %s", b)
	}
}
