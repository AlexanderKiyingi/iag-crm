package store

import (
	"context"
	"testing"
)

// Listing a journey's enrolments answered 500 since 0011 made journey_id a
// uuid: $1 was typed text by its first use ($1 = ''), so the comparison was
// uuid = text (42883) and the sequence page could not show who is enrolled.
func TestIntegration_ListJourneyEnrollments(t *testing.T) {
	f := newDedupeFixture(t)
	ctx := context.Background()

	journey, other := f.repo.NewID(), f.repo.NewID()
	f.exec(`INSERT INTO crm_journeys (id, name) VALUES ($1, 'Welcome'), ($2, 'Other')`, journey, other)

	got, err := f.repo.ListJourneyEnrollments(ctx, journey, 50)
	if err != nil {
		t.Fatalf("list with nobody enrolled: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("got %d enrolments before enrolling anyone", len(got))
	}

	for id, email := range map[string]string{journey: "a@enrol.test", other: "b@enrol.test"} {
		if _, err := f.repo.EnrollInJourney(ctx, id, EnrollInput{SubjectEmail: email, SubjectName: email}); err != nil {
			t.Fatalf("enrol %s: %v", email, err)
		}
	}

	got, err = f.repo.ListJourneyEnrollments(ctx, journey, 50)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(got) != 1 || got[0].SubjectEmail != "a@enrol.test" || got[0].JourneyID != journey {
		t.Fatalf("got %+v, want only a@enrol.test in %s", got, journey)
	}

	all, err := f.repo.ListJourneyEnrollments(ctx, "", 50)
	if err != nil {
		t.Fatalf("list all: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("got %d enrolments across journeys, want 2", len(all))
	}
}
