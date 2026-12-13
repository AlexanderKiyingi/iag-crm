package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func strp(s string) *string { return &s }
func intp(i int) *int       { return &i }
func boolp(b bool) *bool    { return &b }

// A sparse PATCH changes only what was sent, and lead routing reads the new
// values on the next call: an edited rule routes to its new owner, a parked
// rule stops matching, a deleted rule is gone.
func TestIntegration_AssignmentRulePatchAndDeleteRouteLeads(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	repo := New(pool)
	// A region of its own, so rules from other tests never match first.
	region := fmt.Sprintf("rt-region-%d", time.Now().UnixNano())

	rule, err := repo.CreateAssignmentRule(ctx, AssignmentRule{
		Name: "Route A", Region: region, Segment: "retail", OwnerEmail: "a@route.test", Active: true,
	})
	if err != nil {
		t.Fatalf("create rule: %v", err)
	}
	if _, err := repo.CreateTerritory(ctx, "Fallback "+region, region, "terr@route.test"); err != nil {
		t.Fatalf("create territory: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM crm_assignment_rules WHERE region = $1`, region)
		_, _ = pool.Exec(context.Background(), `DELETE FROM crm_territories WHERE region = $1`, region)
	})

	match := func() string {
		t.Helper()
		owner, err := repo.MatchAssignmentOwner(ctx, region, "retail", 50)
		if err != nil {
			t.Fatalf("match: %v", err)
		}
		return owner
	}
	if got := match(); got != "a@route.test" {
		t.Fatalf("before patch: owner %q", got)
	}

	got, err := repo.PatchAssignmentRule(ctx, rule.ID, AssignmentRulePatch{OwnerEmail: strp("b@route.test"), MinScore: intp(10)})
	if err != nil {
		t.Fatalf("patch: %v", err)
	}
	if got.OwnerEmail != "b@route.test" || got.MinScore != 10 || got.Name != "Route A" || got.Segment != "retail" ||
		got.Region != region || got.Priority != 100 || !got.Active || got.ID != rule.ID || got.UpdatedAt.Before(got.CreatedAt) {
		t.Fatalf("patch result: %+v", got)
	}
	if got := match(); got != "b@route.test" {
		t.Fatalf("after owner patch: owner %q", got)
	}

	// min_score above the lead's score: the rule no longer matches, the
	// territory fallback answers.
	if _, err := repo.PatchAssignmentRule(ctx, rule.ID, AssignmentRulePatch{MinScore: intp(90)}); err != nil {
		t.Fatalf("patch min_score: %v", err)
	}
	if got := match(); got != "terr@route.test" {
		t.Fatalf("after min_score patch: owner %q", got)
	}
	if _, err := repo.PatchAssignmentRule(ctx, rule.ID, AssignmentRulePatch{MinScore: intp(0), Active: boolp(false)}); err != nil {
		t.Fatalf("park: %v", err)
	}
	if got := match(); got != "terr@route.test" {
		t.Fatalf("parked rule still routes: owner %q", got)
	}
	if _, err := repo.PatchAssignmentRule(ctx, rule.ID, AssignmentRulePatch{Active: boolp(true)}); err != nil {
		t.Fatalf("unpark: %v", err)
	}
	if got := match(); got != "b@route.test" {
		t.Fatalf("unparked: owner %q", got)
	}

	// An empty patch is a no-op that still returns the row.
	if same, err := repo.PatchAssignmentRule(ctx, rule.ID, AssignmentRulePatch{}); err != nil || same.OwnerEmail != "b@route.test" {
		t.Fatalf("empty patch: %+v %v", same, err)
	}

	if err := repo.DeleteAssignmentRule(ctx, rule.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if got := match(); got != "terr@route.test" {
		t.Fatalf("deleted rule still routes: owner %q", got)
	}
	for _, id := range []string{rule.ID, "not-a-uuid", "00000000-0000-0000-0000-000000000000"} {
		if err := repo.DeleteAssignmentRule(ctx, id); !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("delete %q: %v, want ErrNoRows", id, err)
		}
		if _, err := repo.PatchAssignmentRule(ctx, id, AssignmentRulePatch{Name: strp("x")}); !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("patch %q: %v, want ErrNoRows", id, err)
		}
	}
}

// Territories are matched by region string, never by id: deleting one that a
// lead and a rule "use" (same region) is allowed, leaves their region as it
// was, and only removes the territory's owner from the routing fallback.
func TestIntegration_TerritoryPatchAndDeleteWhileReferenced(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	repo := New(pool)
	region := fmt.Sprintf("rt-terr-%d", time.Now().UnixNano())
	moved := region + "-moved"

	terr, err := repo.CreateTerritory(ctx, "North "+region, region, "north@route.test")
	if err != nil {
		t.Fatalf("create territory: %v", err)
	}
	rule, err := repo.CreateAssignmentRule(ctx, AssignmentRule{
		Name: "Big only", Region: region, MinScore: 95, OwnerEmail: "big@route.test", Active: true,
	})
	if err != nil {
		t.Fatalf("create rule: %v", err)
	}
	lead, err := repo.CreateLead(ctx, LeadInput{
		Name: "Routed", Email: fmt.Sprintf("lead-%d@route.test", time.Now().UnixNano()), Region: region, Owner: "north@route.test",
	})
	if err != nil {
		t.Fatalf("create lead: %v", err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM crm_leads WHERE id = $1`, lead.ID)
		_, _ = pool.Exec(bg, `DELETE FROM crm_assignment_rules WHERE id = $1`, rule.ID)
		_, _ = pool.Exec(bg, `DELETE FROM crm_territories WHERE region IN ($1, $2)`, region, moved)
	})

	got, err := repo.PatchTerritory(ctx, terr.ID, TerritoryPatch{OwnerEmail: strp("north2@route.test")})
	if err != nil {
		t.Fatalf("patch: %v", err)
	}
	if got.OwnerEmail != "north2@route.test" || got.Name != terr.Name || got.Region != region || got.ID != terr.ID {
		t.Fatalf("patch result: %+v", got)
	}
	if owner, _ := repo.MatchAssignmentOwner(ctx, region, "", 10); owner != "north2@route.test" {
		t.Fatalf("fallback after owner patch: %q", owner)
	}
	// Moving the territory to another region moves the fallback with it.
	if _, err := repo.PatchTerritory(ctx, terr.ID, TerritoryPatch{Region: strp(moved)}); err != nil {
		t.Fatalf("patch region: %v", err)
	}
	if owner, _ := repo.MatchAssignmentOwner(ctx, region, "", 10); owner != "" {
		t.Fatalf("old region still routes to %q", owner)
	}
	if owner, _ := repo.MatchAssignmentOwner(ctx, moved, "", 10); owner != "north2@route.test" {
		t.Fatalf("new region routes to %q", owner)
	}
	if _, err := repo.PatchTerritory(ctx, terr.ID, TerritoryPatch{Region: strp(region)}); err != nil {
		t.Fatalf("patch region back: %v", err)
	}

	if err := repo.DeleteTerritory(ctx, terr.ID); err != nil {
		t.Fatalf("delete referenced territory: %v", err)
	}
	after, err := repo.GetLead(ctx, lead.ID)
	if err != nil {
		t.Fatalf("lead after delete: %v", err)
	}
	if after.Region != region || after.Owner != "north@route.test" {
		t.Fatalf("lead changed by territory delete: region %q owner %q", after.Region, after.Owner)
	}
	var ruleRegion string
	if err := pool.QueryRow(ctx, `SELECT region FROM crm_assignment_rules WHERE id = $1`, rule.ID).Scan(&ruleRegion); err != nil || ruleRegion != region {
		t.Fatalf("rule changed by territory delete: %q %v", ruleRegion, err)
	}
	if owner, _ := repo.MatchAssignmentOwner(ctx, region, "", 10); owner != "" {
		t.Fatalf("deleted territory still routes to %q", owner)
	}
	if owner, _ := repo.MatchAssignmentOwner(ctx, region, "", 99); owner != "big@route.test" {
		t.Fatalf("rule stopped routing: %q", owner)
	}

	for _, id := range []string{terr.ID, "not-a-uuid"} {
		if err := repo.DeleteTerritory(ctx, id); !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("delete %q: %v, want ErrNoRows", id, err)
		}
		if _, err := repo.PatchTerritory(ctx, id, TerritoryPatch{Name: strp("x")}); !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("patch %q: %v, want ErrNoRows", id, err)
		}
	}
}
