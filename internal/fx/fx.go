// Package fx answers "what is each currency worth in the base currency today".
//
// Finance owns IAG's exchange rates, so its rate is used while it is recent.
// Where Finance has none, or its newest is over a week old, the day's market
// rate is used instead, and every rate says which it is.
package fx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/iag/crm/backend/internal/financeclient"
	"github.com/iag/crm/backend/internal/store"
)

const (
	// marketURL needs no key and covers UGX. Its terms ask for a link to
	// exchangerate-api.com where the rates are shown (Settings → Currency).
	marketURL      = "https://open.er-api.com/v6/latest/USD"
	marketProvider = "exchangerate-api.com"

	financeMaxAge    = 7 * 24 * time.Hour
	marketMaxAgeDays = 7
	financeCacheFor  = 10 * time.Minute
	retryAfter       = 5 * time.Minute
)

// ErrUnavailable: neither Finance nor the market source has a usable rate.
var ErrUnavailable = errors.New("no exchange rates available")

// Quote is units of the base currency per 1 unit of Currency.
type Quote struct {
	Currency string  `json:"currency"`
	Rate     float64 `json:"rate"`
	Date     string  `json:"date"`
	Source   string  `json:"source"` // finance or market
}

// Daily is the answer for one base currency.
type Daily struct {
	Base     string  `json:"base"`
	Date     string  `json:"date"`
	Provider string  `json:"provider"`
	Quotes   []Quote `json:"quotes"`
}

// Store keeps each day's market rates.
type Store interface {
	LatestFXDay(ctx context.Context, maxAgeDays int) (store.FXDay, error)
	SaveFXDay(ctx context.Context, d store.FXDay) error
}

// Finance reads Finance's rates.
type Finance interface {
	Enabled() bool
	ExchangeRates(ctx context.Context) (string, []financeclient.ExchangeRate, error)
}

// Service is safe for concurrent use.
type Service struct {
	Store   Store
	Finance Finance
	HTTP    *http.Client
	URL     string
	Now     func() time.Time

	mu          sync.Mutex
	marketRetry time.Time

	finMu    sync.Mutex
	finBase  string
	finRates []financeclient.ExchangeRate
	finUntil time.Time
}

// New returns a Service using the public market source.
func New(st Store, fin Finance) *Service {
	return &Service{Store: st, Finance: fin, HTTP: &http.Client{Timeout: 8 * time.Second}, URL: marketURL, Now: time.Now}
}

// Daily returns a rate for each currency it can; currencies nobody quotes are left out.
func (s *Service) Daily(ctx context.Context, base string, currencies []string) (Daily, error) {
	out := Daily{Base: base, Date: s.Now().UTC().Format("2006-01-02"), Quotes: []Quote{}}
	fin := s.financeRates(ctx, base)
	day, err := s.market(ctx)
	if err != nil {
		slog.Warn("fx: market rates unavailable", "err", err)
	}
	usedMarket := false
	for _, cur := range currencies {
		if cur == base {
			continue
		}
		if r, ok := fin[cur]; ok {
			out.Quotes = append(out.Quotes, r)
			continue
		}
		b, c := day.USDRates[base], day.USDRates[cur]
		if b > 0 && c > 0 {
			usedMarket = true
			out.Quotes = append(out.Quotes, Quote{Currency: cur, Rate: round(b / c), Date: day.Date.UTC().Format("2006-01-02"), Source: "market"})
		}
	}
	if len(out.Quotes) == 0 {
		return out, ErrUnavailable
	}
	out.Provider = "Finance"
	if usedMarket {
		out.Provider = day.Provider
	}
	return out, nil
}

// round keeps 4 decimals on a rate of 1 or more and 8 below it.
func round(v float64) float64 {
	p := 1e4
	if v < 1 {
		p = 1e8
	}
	return math.Round(v*p) / p
}

// financeRates is Finance's newest recent rate per currency. Finance being
// unreachable is not an error here: the market rate stands in.
func (s *Service) financeRates(ctx context.Context, base string) map[string]Quote {
	if s.Finance == nil || !s.Finance.Enabled() {
		return nil
	}
	s.finMu.Lock()
	defer s.finMu.Unlock()
	now := s.Now()
	if now.After(s.finUntil) {
		fctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		finBase, rates, err := s.Finance.ExchangeRates(fctx)
		cancel()
		s.finBase, s.finRates, s.finUntil = finBase, rates, now.Add(financeCacheFor)
		if err != nil {
			slog.Warn("fx: finance rates unavailable, using market rates", "err", err)
			s.finUntil = now.Add(retryAfter)
		}
	}
	if !strings.EqualFold(s.finBase, base) {
		return nil
	}
	out := map[string]Quote{}
	for _, r := range s.finRates {
		asOf, err := time.Parse("2006-01-02", r.AsOf)
		cur := strings.ToUpper(r.Currency)
		if err != nil || r.Rate <= 0 || asOf.After(now) || now.Sub(asOf) > financeMaxAge {
			continue
		}
		if have, ok := out[cur]; !ok || r.AsOf > have.Date {
			out[cur] = Quote{Currency: cur, Rate: r.Rate, Date: r.AsOf, Source: "finance"}
		}
	}
	return out
}

// market returns today's market rates, fetching them once a day. When the
// source fails, the newest stored day is used and the source is left alone for
// a few minutes.
func (s *Service) market(ctx context.Context) (store.FXDay, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.Now().UTC()
	stored, err := s.Store.LatestFXDay(ctx, marketMaxAgeDays)
	if err != nil {
		return store.FXDay{}, err
	}
	if len(stored.USDRates) > 0 && stored.Date.UTC().Format("2006-01-02") == now.Format("2006-01-02") {
		return stored, nil
	}
	if now.Before(s.marketRetry) {
		return stored, nil
	}
	fresh, err := s.fetch(ctx, now)
	if err != nil {
		s.marketRetry = now.Add(retryAfter)
		return stored, err
	}
	if err := s.Store.SaveFXDay(ctx, fresh); err != nil {
		slog.Warn("fx: could not store today's rates", "err", err)
	}
	return fresh, nil
}

func (s *Service) fetch(ctx context.Context, now time.Time) (store.FXDay, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URL, nil)
	if err != nil {
		return store.FXDay{}, err
	}
	resp, err := s.HTTP.Do(req)
	if err != nil {
		return store.FXDay{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return store.FXDay{}, fmt.Errorf("market rates answered %s", resp.Status)
	}
	var body struct {
		Result string             `json:"result"`
		Base   string             `json:"base_code"`
		Rates  map[string]float64 `json:"rates"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return store.FXDay{}, err
	}
	if body.Result != "success" || body.Base != "USD" || len(body.Rates) == 0 {
		return store.FXDay{}, fmt.Errorf("market rates answered result=%q base=%q", body.Result, body.Base)
	}
	return store.FXDay{Date: now, Provider: marketProvider, USDRates: body.Rates}, nil
}
