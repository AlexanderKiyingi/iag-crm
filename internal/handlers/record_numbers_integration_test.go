package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	crmDB "github.com/iag/crm/backend/db"
	"github.com/iag/crm/backend/internal/ctxkeys"
	"github.com/iag/crm/backend/internal/migrate"
	"github.com/iag/crm/backend/internal/platformauth"
	"github.com/iag/crm/backend/internal/store"
)

var dealCodePattern = regexp.MustCompile(`^DEAL-[0-9]{4,}$`)

// Records get readable numbers on insert, and GET /resolve/:kind/:number turns
// a number back into the record under the same checks as opening it.
func TestIntegration_RecordNumbersResolveUnderTheSameChecks(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	if _, err := migrate.Up(ctx, pool, crmDB.Migrations()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := store.New(pool)
	stamp := time.Now().Format("150405.000000")
	owner := "owner-" + stamp + "@numbers.test"

	// Numbers are minted on insert, distinct under concurrency.
	var mu sync.Mutex
	var deals []string
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			d, err := repo.CreateDeal(ctx, store.DealInput{Name: fmt.Sprintf("Numbered %s %d", stamp, i), Stage: "lead", Owner: owner})
			if err != nil {
				t.Errorf("create deal %d: %v", i, err)
				return
			}
			mu.Lock()
			deals = append(deals, d.ID)
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	t.Cleanup(func() {
		for _, id := range deals {
			_, _ = pool.Exec(context.Background(), `DELETE FROM crm_deals WHERE id = $1`, id)
		}
	})
	seen := map[string]bool{}
	var first struct{ id, code string }
	for _, id := range deals {
		d, err := repo.GetDeal(ctx, id)
		if err != nil {
			t.Fatalf("get deal: %v", err)
		}
		if !dealCodePattern.MatchString(d.Code) || seen[d.Code] {
			t.Fatalf("deal code %q is malformed or repeated", d.Code)
		}
		seen[d.Code] = true
		first.id, first.code = d.ID, d.Code
	}

	serve := func(email string, groups []string, perms []string) *gin.Engine {
		gin.SetMode(gin.TestMode)
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set(ctxkeys.Claims, &platformauth.Claims{Email: email, Groups: groups, Permissions: perms})
		})
		r.GET("/resolve/:kind/:number", (&API{Repo: repo}).ResolveRecord)
		return r
	}
	get := func(r *gin.Engine, path string) (int, string) {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w.Code, w.Body.String()
	}

	ownerRep := serve(owner, []string{"sales_rep"}, []string{"deals.read"})
	code, body := get(ownerRep, "/resolve/deal/"+strings.ToLower(first.code))
	if code != http.StatusOK {
		t.Fatalf("owner resolve: %d %s", code, body)
	}
	var got struct{ ID string }
	_ = json.Unmarshal([]byte(body), &got)
	if got.ID != first.id {
		t.Fatalf("resolved %q, want %q", got.ID, first.id)
	}

	// Another rep's record is 404, exactly like GET /deals/:id.
	if code, body := get(serve("someone-else@numbers.test", []string{"sales_rep"}, []string{"deals.read"}), "/resolve/deal/"+first.code); code != http.StatusNotFound {
		t.Fatalf("other rep resolve: %d %s, want 404", code, body)
	}
	// No read permission for the kind is 403.
	if code, body := get(serve(owner, []string{"sales_rep"}, []string{"quotes.read"}), "/resolve/deal/"+first.code); code != http.StatusForbidden {
		t.Fatalf("no deals.read: %d %s, want 403", code, body)
	}
	// Search finds the deal by its number and hands the number back for links.
	hits, err := repo.GlobalSearch(ctx, first.code, 10, owner)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(hits) != 1 || hits[0]["id"] != first.id || hits[0]["code"] != first.code {
		t.Fatalf("search by number = %v, want the one deal with code %s", hits, first.code)
	}
	// Unknown numbers and kinds are 404.
	for _, p := range []string{"/resolve/deal/DEAL-99999999", "/resolve/widget/" + first.code} {
		if code, body := get(ownerRep, p); code != http.StatusNotFound {
			t.Fatalf("GET %s: %d %s, want 404", p, code, body)
		}
	}
}
