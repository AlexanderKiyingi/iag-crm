package handlers

import (
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"

	"github.com/alvor-technologies/iag-platform-go/apierr"
	"github.com/iag/crm/backend/internal/auth"
	"github.com/iag/crm/backend/internal/store"
)

// resolvePerm is the read permission each kind needs, the same one its own
// GET /<kind>/:id route requires.
var resolvePerm = map[string]string{
	"account":  "accounts.read",
	"contact":  "contacts.read",
	"lead":     "leads.read",
	"deal":     "deals.read",
	"activity": "activities.read",
	"quote":    "quotes.read",
	"case":     "tickets.read",
	"sequence": "journeys.read",
}

// Numbers are easier to guess than uuids. Guessing gains nothing — every
// resolve applies the record's own read checks — but a run of misses is
// someone walking the numbers, so after resolveMissLimit misses in
// resolveMissWindow a caller is refused (429) until the window passes, and
// the cut-off is logged. Per process: each replica counts its own.
const (
	resolveMissLimit  = 30
	resolveMissWindow = 10 * time.Minute
)

type missCounter struct {
	mu   sync.Mutex
	now  func() time.Time
	seen map[string]*missWindow
}

type missWindow struct {
	start time.Time
	n     int
}

var resolveMisses = &missCounter{now: time.Now, seen: map[string]*missWindow{}}

// blocked reports whether who has used up the window's misses.
func (m *missCounter) blocked(who string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	w := m.seen[who]
	if w == nil || m.now().Sub(w.start) >= resolveMissWindow {
		return false
	}
	return w.n >= resolveMissLimit
}

// miss counts one miss for who; true when it is the one that reaches the limit.
func (m *missCounter) miss(who string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	w := m.seen[who]
	if w == nil || now.Sub(w.start) >= resolveMissWindow {
		// Drop expired windows as they are replaced, so the map stays small.
		for k, old := range m.seen {
			if now.Sub(old.start) >= resolveMissWindow {
				delete(m.seen, k)
			}
		}
		w = &missWindow{start: now}
		m.seen[who] = w
	}
	w.n++
	return w.n == resolveMissLimit
}

// ResolveRecord answers GET /v1/resolve/:kind/:number with {"id": ...}: the
// record a link's number (DEAL-0003, QT-0001) stands for, so addresses carry
// numbers instead of uuids. It applies the read permission and the per-rep
// check of opening the record: another rep's record is 404, like GET by id.
func (h *API) ResolveRecord(c *gin.Context) {
	kind := c.Param("kind")
	perm, ok := resolvePerm[kind]
	if !ok {
		notFound(c)
		return
	}
	if !auth.HasPerm(c, perm) {
		apierr.Forbidden(c, "permission denied: "+perm)
		return
	}
	who := callerEmail(c)
	if resolveMisses.blocked(who) {
		apierr.JSONStatus(c, http.StatusTooManyRequests, "too many unknown record numbers; try again later")
		return
	}
	missed := func() {
		if resolveMisses.miss(who) {
			slog.Warn("resolve: caller hit the unknown-number limit", "caller", who, "kind", kind, "limit", resolveMissLimit, "window", resolveMissWindow.String())
		}
	}
	id, owner, err := h.Repo.ResolveRecord(c.Request.Context(), kind, c.Param("number"))
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, store.ErrUnknownKind) {
		missed()
		notFound(c)
		return
	}
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "resolve failed")
		return
	}
	if !enforceOwner(c, owner) {
		// Another rep's record answers 404 and counts as a miss, so the
		// limit cannot tell a caller which numbers exist.
		missed()
		return
	}
	c.JSON(http.StatusOK, gin.H{"id": id})
}
