package store

import (
	"errors"
	"testing"
	"time"
)

func TestNormalizeCompanyName(t *testing.T) {
	cases := map[string]string{
		"Acme Ltd":                 "acme",
		"  ACME limited ":          "acme",
		"Acme (U) Ltd.":            "acme",
		"Acme Co.":                 "acme",
		"The Acme Company":         "acme",
		"Kyagalanyi Coffee Ltd":    "kyagalanyi coffee",
		"Co-operative Union":       "co operative union",
		"Smith & Sons":             "smith and sons",
		"Limited":                  "limited",
		"Co Ltd":                   "co ltd",
		"":                         "",
		"Ugacof (U) Limited, Inc.": "ugacof",
	}
	for in, want := range cases {
		if got := NormalizeCompanyName(in); got != want {
			t.Errorf("NormalizeCompanyName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNormalizePersonName(t *testing.T) {
	if got := NormalizePersonName("  Okello,  JOHN-Paul "); got != "okello john paul" {
		t.Fatalf("got %q", got)
	}
}

func TestNormalizeEmailAndPhone(t *testing.T) {
	if NormalizeEmail(" Sales@Acme.COM ") != "sales@acme.com" {
		t.Error("email not lowercased/trimmed")
	}
	for _, bad := range []string{"", "n/a", "@acme.com", "sales@"} {
		if NormalizeEmail(bad) != "" {
			t.Errorf("NormalizeEmail(%q) should be empty", bad)
		}
	}
	if a, b := NormalizePhone("0772 123 456"), NormalizePhone("+256 (772) 123-456"); a != b || a != "772123456" {
		t.Errorf("local and international forms differ: %q vs %q", a, b)
	}
	if NormalizePhone("12-34") != "" {
		t.Error("short numbers must not match")
	}
}

func cand(id, name, email, phone string, created int) dupCandidate {
	return dupCandidate{
		member: DuplicateMember{ID: id, Name: name, CreatedAt: time.Unix(int64(created), 0)},
		keys: map[string]string{
			DupReasonName:  NormalizeCompanyName(name),
			DupReasonEmail: NormalizeEmail(email),
			DupReasonPhone: NormalizePhone(phone),
		},
	}
}

func TestGroupDuplicates(t *testing.T) {
	groups := groupDuplicates([]dupCandidate{
		cand("a", "Acme Ltd", "", "", 3),
		cand("b", "ACME Limited", "x@acme.com", "", 1),
		cand("c", "Other", "X@acme.com", "0772123456", 2),
		cand("d", "Unrelated", "", "+256772123456", 4),
		cand("e", "Alone", "", "", 5),
		cand("f", "Beta", "", "", 6),
		cand("g", "Beta Co", "", "", 7),
	})
	if len(groups) != 2 {
		t.Fatalf("want 2 groups, got %d: %+v", len(groups), groups)
	}
	big := groups[0]
	if len(big.Members) != 4 {
		t.Fatalf("transitive group should have 4 members, got %+v", big.Members)
	}
	if big.Members[0].ID != "b" || big.Key != "b" {
		t.Errorf("members should be oldest first, got %s", big.Members[0].ID)
	}
	if want := []string{"name", "email", "phone"}; len(big.Reasons) != 3 || big.Reasons[0] != want[0] || big.Reasons[1] != want[1] || big.Reasons[2] != want[2] {
		t.Errorf("reasons = %v, want %v", big.Reasons, want)
	}
	if len(groups[1].Members) != 2 || groups[1].Reasons[0] != "name" {
		t.Errorf("Beta group wrong: %+v", groups[1])
	}
}

func TestSuggestSurvivorPrefersReferencesThenAge(t *testing.T) {
	ms := []DuplicateMember{
		{ID: "old", References: map[string]int{"deals": 1}},
		{ID: "busy", References: map[string]int{"deals": 1, "quotes": 2}},
		{ID: "tie", References: map[string]int{"deals": 3}},
	}
	if got := suggestSurvivor(ms); got != "busy" {
		t.Errorf("got %s, want busy (first with most references)", got)
	}
}

func TestValidateMerge(t *testing.T) {
	s := "11111111-1111-4111-8111-111111111111"
	d := "22222222-2222-4222-8222-222222222222"
	if _, _, err := validateMerge(MergeInput{SurvivorID: s, FromIDs: []string{d, s}}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("self-merge: got %v", err)
	}
	if _, _, err := validateMerge(MergeInput{SurvivorID: s}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("empty from_ids: got %v", err)
	}
	if _, _, err := validateMerge(MergeInput{SurvivorID: s, FromIDs: []string{"ACC-1"}}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("non-uuid from id: got %v", err)
	}
	if _, _, err := validateMerge(MergeInput{SurvivorID: "nope", FromIDs: []string{d}}); !errors.Is(err, ErrNotFound) {
		t.Errorf("bad survivor: got %v", err)
	}
	surv, from, err := validateMerge(MergeInput{SurvivorID: s, FromIDs: []string{d, " " + d + " ", ""}})
	if err != nil || surv != s || len(from) != 1 {
		t.Errorf("dedupe/trim: %v %v %v", surv, from, err)
	}
}
