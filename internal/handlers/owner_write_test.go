package handlers

import (
	"os"
	"strings"
	"testing"
)

// A sales rep's reads were owner-scoped (enforceOwner on every Get), but the
// writes took any id: a rep could update or delete another rep's deal, quote
// or account by id. Every write on an owner-scoped table must run
// ownerMayWrite first; a handler added without it fails here.
func TestEveryScopedWriteChecksOwner(t *testing.T) {
	cases := map[string][]string{
		"entities.go": {
			"PatchAccount", "DeleteAccount", "PatchContact", "PatchLead", "ConvertLead",
			"DeleteLead", "PatchDeal", "SetDealStage", "DeleteDeal", "PatchQuote",
			"DeleteQuote", "PatchTicket", "DeleteTicket", "PatchCampaign",
			"DeleteCampaign", "PatchActivity", "DeleteActivity",
		},
		"actions.go": {"MarkDealWon", "DeleteContact"},
	}
	for file, names := range cases {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range names {
			body := handlerBody(string(src), name)
			if body == "" {
				t.Errorf("%s: handler not found in %s", name, file)
				continue
			}
			if !strings.Contains(body, "h.ownerMayWrite(c, \"crm_") {
				t.Errorf("%s does not check the record's owner before writing", name)
			}
		}
	}
}
