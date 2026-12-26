package fx

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/iag/crm/backend/internal/financeclient"
	"github.com/iag/crm/backend/internal/store"
)

type memStore struct{ day store.FXDay }

func (m *memStore) LatestFXDay(context.Context, int) (store.FXDay, error) { return m.day, nil }
func (m *memStore) SaveFXDay(_ context.Context, d store.FXDay) error      { m.day = d; return nil }

type fakeFinance struct {
	base  string
	rates []financeclient.ExchangeRate
	err   error
}

func (f fakeFinance) Enabled() bool { return true }
func (f fakeFinance) ExchangeRates(context.Context) (string, []financeclient.ExchangeRate, error) {
	return f.base, f.rates, f.err
}

func newTest(t *testing.T, fin Finance, status int) (*Service, *memStore, *int) {
	t.Helper()
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"result":"success","base_code":"USD","rates":{"USD":1,"UGX":4000,"EUR":0.8,"KES":130}}`))
	}))
	t.Cleanup(srv.Close)
	st := &memStore{}
	s := New(st, fin)
	s.URL, s.Now = srv.URL, func() time.Time { return time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC) }
	return s, st, &calls
}

func TestDailyPrefersARecentFinanceRate(t *testing.T) {
	s, _, calls := newTest(t, fakeFinance{base: "UGX", rates: []financeclient.ExchangeRate{
		{Currency: "USD", Rate: 3700, AsOf: "2026-06-21"}, // stale: the market rate is used
		{Currency: "EUR", Rate: 4900, AsOf: "2026-12-20"},
		{Currency: "EUR", Rate: 4950, AsOf: "2026-12-24"},
		{Currency: "KES", Rate: 99, AsOf: "2027-01-01"}, // not in force yet
	}}, 200)
	d, err := s.Daily(context.Background(), "UGX", []string{"USD", "EUR", "KES", "UGX", "ZZZ"})
	if err != nil {
		t.Fatal(err)
	}
	want := []Quote{
		{"USD", 4000, "2026-12-26", "market"}, {"EUR", 4950, "2026-12-24", "finance"}, {"KES", 30.7692, "2026-12-26", "market"},
	}
	if len(d.Quotes) != len(want) {
		t.Fatalf("quotes = %+v", d.Quotes)
	}
	for i := range want {
		if d.Quotes[i] != want[i] {
			t.Errorf("quote %d = %+v, want %+v", i, d.Quotes[i], want[i])
		}
	}
	if _, err := s.Daily(context.Background(), "UGX", []string{"USD"}); err != nil || *calls != 1 {
		t.Errorf("second read: err %v, %d market calls, want 1 a day", err, *calls)
	}
}

func TestDailyIgnoresFinanceRatesInAnotherBase(t *testing.T) {
	s, _, _ := newTest(t, fakeFinance{base: "UGX", rates: []financeclient.ExchangeRate{{Currency: "EUR", Rate: 4950, AsOf: "2026-12-24"}}}, 200)
	d, err := s.Daily(context.Background(), "USD", []string{"EUR"})
	if err != nil || d.Quotes[0].Source != "market" || d.Quotes[0].Rate != 1.25 {
		t.Fatalf("got %+v, %v", d, err)
	}
}

func TestDailyFallsBackToTheLastStoredDay(t *testing.T) {
	s, st, calls := newTest(t, fakeFinance{err: errors.New("down")}, 503)
	if _, err := s.Daily(context.Background(), "UGX", []string{"USD"}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
	st.day = store.FXDay{Date: time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC), Provider: "p", USDRates: map[string]float64{"USD": 1, "UGX": 3990}}
	d, err := s.Daily(context.Background(), "UGX", []string{"USD"})
	if err != nil || d.Quotes[0].Rate != 3990 || d.Quotes[0].Date != "2026-12-25" {
		t.Fatalf("got %+v, %v", d, err)
	}
	if *calls != 1 {
		t.Errorf("%d market calls while it is failing, want 1", *calls)
	}
}
