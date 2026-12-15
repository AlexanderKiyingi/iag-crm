package handlers

import (
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/alvor-technologies/iag-platform-go/apierr"
	"github.com/iag/crm/backend/internal/auth"
)

// ClientErrorAction is the audit action every frontend error is filed under,
// so the Audit Log can filter on it and a caller can never write any other
// action through this route.
const ClientErrorAction = "frontend.error"

const (
	clientErrorTitleMax  = 200
	clientErrorDetailMax = 2000
	clientErrorPathMax   = 300
	// Per person, per window: a page stuck in an error loop must not flood
	// the audit table. Counts are per replica, which is close enough.
	clientErrorBurst  = 30
	clientErrorWindow = time.Minute
)

// ClientErrorInput is what the CRM frontend sends when it hides an error
// from the user: the message it would have shown and where it happened.
type ClientErrorInput struct {
	Title  string `json:"title"`
	Detail string `json:"detail"`
	Path   string `json:"path"`
}

// clip trims, flattens control characters and cuts s to max runes.
func clip(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max-1]) + "…"
}

// ClientErrorDetail renders the audit detail line: "title — detail · on path".
func ClientErrorDetail(in ClientErrorInput) string {
	parts := clip(in.Title, clientErrorTitleMax)
	if d := clip(in.Detail, clientErrorDetailMax); d != "" && d != parts {
		parts += " — " + d
	}
	if p := clip(in.Path, clientErrorPathMax); p != "" {
		parts += " · on " + p
	}
	return parts
}

type clientErrorLimiter struct {
	mu   sync.Mutex
	seen map[string][]time.Time
}

func (l *clientErrorLimiter) allow(who string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.seen == nil {
		l.seen = map[string][]time.Time{}
	}
	cutoff := now.Add(-clientErrorWindow)
	kept := l.seen[who][:0]
	for _, t := range l.seen[who] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= clientErrorBurst {
		l.seen[who] = kept
		return false
	}
	l.seen[who] = append(kept, now)
	// Drop people with nothing left in the window so the map stays small.
	if len(l.seen) > 1000 {
		for k, v := range l.seen {
			if len(v) == 0 || !v[len(v)-1].After(cutoff) {
				delete(l.seen, k)
			}
		}
	}
	return true
}

var clientErrors clientErrorLimiter

// AppendClientError files an error the frontend hid from its user in the CRM
// audit log (action "frontend.error"). Any signed-in CRM user may call it,
// unlike POST /audit, because the action is fixed and the text is clipped.
// Over the per-person limit it answers 202 and drops the entry.
func (h *API) AppendClientError(c *gin.Context) {
	var in ClientErrorInput
	if err := c.ShouldBindJSON(&in); err != nil || strings.TrimSpace(in.Title) == "" {
		badRequest(c, "title is required")
		return
	}
	who := auth.ActorName(c)
	if !clientErrors.allow(who, time.Now()) {
		c.Status(http.StatusAccepted)
		return
	}
	entry, err := h.Repo.AppendAudit(c.Request.Context(), ClientErrorAction, ClientErrorDetail(in), who)
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "audit append failed")
		return
	}
	c.JSON(http.StatusCreated, entry)
}
