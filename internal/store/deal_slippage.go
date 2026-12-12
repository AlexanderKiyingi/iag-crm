package store

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/iag/crm/backend/internal/models"
)

// Slippage (pipeline waterfall) for one calendar quarter, per currency.
//
// The population is "open deals whose expected close (close_date) falls inside
// the quarter". The report replays crm_deal_history over the quarter and
// counts every deal entering or leaving that population, by cause:
//
//	starting    in the population at T0 (the quarter's start; see below)
//	added       created during the window with a close date inside the
//	            quarter — or reopened (won/lost back to an open stage) with a
//	            close date inside the quarter
//	pulled_in   close date moved into the quarter from outside it: from a
//	            later date (the usual case), an earlier one, or none
//	slipped_out close date moved from inside the quarter to outside it: to a
//	            later date (the usual case), an earlier one, or cleared
//	won / lost  left the population by being won / lost during the window
//	ending      in the population at the cutoff
//
// The window is [T0, cutoff) with T0 = quarter start and cutoff = min(now,
// quarter end). For the current quarter the ending is therefore "open and
// closing in the quarter now"; for a past quarter it is the position at the
// quarter's end, so later edits do not restate a closed quarter; for a future
// quarter T0 = cutoff = now and starting = ending = the current position.
//
// Counts always reconcile: starting + added + pulled_in - slipped_out - won -
// lost = ending. Money reconciles unless an amount or currency was edited while
// the deal was inside the population: each movement is valued at the amount and
// currency the deal had at that moment (a won / lost exit at the amount it was
// closed with, every other movement at the amount before it), and the ending at
// the cutoff.
//
// A deal created already won or lost with a close date in the quarter counts
// as added and then won / lost.
//
// History starts with migration 0023. A deal with no history rows for a field
// is taken to have had its current value all along (so starting, for deals
// last edited before the migration, is reconstructed from current state),
// except for the stage of a deal that is now won or lost: it is treated as open
// until its won_at / lost_at.
type SlippageRow struct {
	Currency        string  `json:"currency"`
	Starting        float64 `json:"starting"`
	Added           float64 `json:"added"`
	PulledIn        float64 `json:"pulled_in"`
	SlippedOut      float64 `json:"slipped_out"`
	Won             float64 `json:"won"`
	Lost            float64 `json:"lost"`
	Ending          float64 `json:"ending"`
	StartingCount   int     `json:"starting_count"`
	AddedCount      int     `json:"added_count"`
	PulledInCount   int     `json:"pulled_in_count"`
	SlippedOutCount int     `json:"slipped_out_count"`
	WonCount        int     `json:"won_count"`
	LostCount       int     `json:"lost_count"`
	EndingCount     int     `json:"ending_count"`
}

// SlippageReport is the waterfall plus the window it was computed over.
type SlippageReport struct {
	Period      string        `json:"period"`
	PeriodStart string        `json:"period_start"` // first day, YYYY-MM-DD
	PeriodEnd   string        `json:"period_end"`   // last day, YYYY-MM-DD
	AsOf        time.Time     `json:"as_of"`        // the cutoff
	Rows        []SlippageRow `json:"rows"`
}

var quarterRe = regexp.MustCompile(`^(\d{4})-Q([1-4])$`)

// ParseQuarter parses "YYYY-Qn" into its UTC [start, end) bounds.
func ParseQuarter(period string) (time.Time, time.Time, error) {
	m := quarterRe.FindStringSubmatch(period)
	if m == nil {
		return time.Time{}, time.Time{}, fmt.Errorf("%w: period must be YYYY-Qn", ErrInvalidInput)
	}
	year, _ := strconv.Atoi(m[1])
	q, _ := strconv.Atoi(m[2])
	start := time.Date(year, time.Month((q-1)*3+1), 1, 0, 0, 0, 0, time.UTC)
	return start, start.AddDate(0, 3, 0), nil
}

// CurrentQuarter is "YYYY-Qn" for t (UTC).
func CurrentQuarter(t time.Time) string { return currentSalesPeriod(t.UTC()) }

type slipChange struct {
	at       time.Time
	from, to any
}

type slipDeal struct {
	id        string
	createdAt time.Time
	current   slipState
	changes   map[string][]slipChange
}

type slipState struct {
	stage    string
	amount   float64
	currency string
	close    string // YYYY-MM-DD, "" = none
}

// DealSlippage computes the waterfall for period ("YYYY-Qn") as of now. owner
// narrows to one owner; scope is the enforced sales-rep boundary (ANDed).
func (r *Repository) DealSlippage(ctx context.Context, period string, now time.Time, owner, scope string) (SlippageReport, error) {
	start, end, err := ParseQuarter(period)
	if err != nil {
		return SlippageReport{}, err
	}
	now = now.UTC()
	cutoff := end
	if now.Before(cutoff) {
		cutoff = now
	}
	t0 := start
	if cutoff.Before(t0) {
		t0 = cutoff
	}
	ps, pe := start.Format("2006-01-02"), end.Format("2006-01-02")

	where := []string{"d.created_at < $1"}
	// The bounds go in twice: as dates for the column and as text for the
	// JSONB history values ("YYYY-MM-DD" sorts as it reads).
	args := []any{cutoff, ps, pe, ps, pe}
	i := 6
	where, args = applyScope(ListOpts{ScopeOwner: scope}, "d.owner", where, args, &i)
	if owner != "" {
		where = append(where, fmt.Sprintf("d.owner = $%d", i))
		args = append(args, owner)
	}
	whereSQL := strings.Join(where, " AND ") + " AND "
	rows, err := r.db(ctx).Query(ctx, `
		SELECT d.id::text, d.created_at, d.stage, d.amount::float8, d.currency,
		       to_char(d.close_date, 'YYYY-MM-DD'), d.won_at, d.lost_at
		FROM crm_deals d
		WHERE `+whereSQL+`(
		      (d.close_date >= $2::date AND d.close_date < $3::date)
		   OR EXISTS (
		      SELECT 1 FROM crm_deal_history h
		      WHERE h.deal_id = d.id AND h.field = 'close_date'
		        AND (((h.from_value #>> '{}') >= $4::text AND (h.from_value #>> '{}') < $5::text)
		          OR ((h.to_value   #>> '{}') >= $4::text AND (h.to_value   #>> '{}') < $5::text))))`, args...)
	if err != nil {
		return SlippageReport{}, err
	}
	deals := map[string]*slipDeal{}
	var ids []string
	for rows.Next() {
		var d slipDeal
		var closeDate *string
		var wonAt, lostAt *time.Time
		if err := rows.Scan(&d.id, &d.createdAt, &d.current.stage, &d.current.amount, &d.current.currency,
			&closeDate, &wonAt, &lostAt); err != nil {
			rows.Close()
			return SlippageReport{}, err
		}
		if closeDate != nil {
			d.current.close = *closeDate
		}
		d.changes = map[string][]slipChange{}
		// Pre-history close of a deal that is now won/lost: open until then.
		closedAt := wonAt
		if closedAt == nil {
			closedAt = lostAt
		}
		if closedAt != nil && (d.current.stage == models.DealStageWon || d.current.stage == models.DealStageLost) {
			d.changes["_stage_synth"] = []slipChange{{at: *closedAt, from: "open", to: d.current.stage}}
		}
		deals[d.id] = &d
		ids = append(ids, d.id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return SlippageReport{}, err
	}

	if len(ids) > 0 {
		hrows, err := r.db(ctx).Query(ctx, `
			SELECT deal_id::text, field, from_value, to_value, changed_at
			FROM crm_deal_history
			WHERE deal_id::text = ANY($1) AND field IN ('stage', 'amount', 'currency', 'close_date')
			ORDER BY changed_at, id`, ids)
		if err != nil {
			return SlippageReport{}, err
		}
		for hrows.Next() {
			var id, field string
			var from, to []byte
			var at time.Time
			if err := hrows.Scan(&id, &field, &from, &to, &at); err != nil {
				hrows.Close()
				return SlippageReport{}, err
			}
			d := deals[id]
			if d == nil {
				continue
			}
			if from == nil {
				// The creation row: it describes the deal as created.
				at = d.createdAt
			}
			d.changes[field] = append(d.changes[field], slipChange{at: at, from: decodeJSONValue(from), to: decodeJSONValue(to)})
		}
		hrows.Close()
		if err := hrows.Err(); err != nil {
			return SlippageReport{}, err
		}
	}

	acc := map[string]*SlippageRow{}
	row := func(cur string) *SlippageRow {
		if acc[cur] == nil {
			acc[cur] = &SlippageRow{Currency: cur}
		}
		return acc[cur]
	}
	for _, id := range ids {
		slipReplay(deals[id], t0, cutoff, ps, pe, row)
	}

	out := SlippageReport{
		Period:      period,
		PeriodStart: ps,
		PeriodEnd:   end.AddDate(0, 0, -1).Format("2006-01-02"),
		AsOf:        cutoff,
		Rows:        []SlippageRow{},
	}
	for _, r := range acc {
		for _, p := range []*float64{&r.Starting, &r.Added, &r.PulledIn, &r.SlippedOut, &r.Won, &r.Lost, &r.Ending} {
			*p = round2(*p)
		}
		out.Rows = append(out.Rows, *r)
	}
	sort.Slice(out.Rows, func(a, b int) bool { return out.Rows[a].Currency < out.Rows[b].Currency })
	return out, nil
}

// slipReplay walks one deal through the window and adds its movements.
func slipReplay(d *slipDeal, t0, cutoff time.Time, ps, pe string, row func(string) *SlippageRow) {
	if _, ok := d.changes["stage"]; ok {
		delete(d.changes, "_stage_synth")
	} else if synth, ok := d.changes["_stage_synth"]; ok {
		d.changes["stage"] = synth
		delete(d.changes, "_stage_synth")
	}
	member := func(s slipState) bool {
		return s.stage != models.DealStageWon && s.stage != models.DealStageLost &&
			s.close != "" && s.close >= ps && s.close < pe
	}
	closedStage := func(s string) bool { return s == models.DealStageWon || s == models.DealStageLost }

	var prev slipState
	var in bool
	from := t0
	if d.createdAt.Before(t0) {
		prev = d.stateAt(t0)
		in = member(prev)
		if in {
			r := row(prev.currency)
			r.Starting += prev.amount
			r.StartingCount++
		}
	} else {
		// Created inside the window.
		prev = d.stateAt(d.createdAt)
		from = d.createdAt
		if prev.close != "" && prev.close >= ps && prev.close < pe {
			r := row(prev.currency)
			r.Added += prev.amount
			r.AddedCount++
			in = true
			if closedStage(prev.stage) {
				slipExit(r, prev)
				in = false
			}
		}
	}

	for _, at := range d.eventTimes(from, cutoff) {
		s := d.stateAt(at)
		now := member(s)
		switch {
		case in && !now:
			if closedStage(s.stage) {
				slipExit(row(s.currency), s)
			} else {
				r := row(prev.currency)
				r.SlippedOut += prev.amount
				r.SlippedOutCount++
			}
		case !in && now:
			r := row(s.currency)
			if closedStage(prev.stage) {
				r.Added += s.amount // reopened
				r.AddedCount++
			} else {
				r.PulledIn += s.amount
				r.PulledInCount++
			}
		}
		prev, in = s, now
	}
	if in {
		r := row(prev.currency)
		r.Ending += prev.amount
		r.EndingCount++
	}
}

func slipExit(r *SlippageRow, s slipState) {
	if s.stage == models.DealStageWon {
		r.Won += s.amount
		r.WonCount++
		return
	}
	r.Lost += s.amount
	r.LostCount++
}

// eventTimes are the distinct change times strictly after from and before
// cutoff, ascending.
func (d *slipDeal) eventTimes(from, cutoff time.Time) []time.Time {
	seen := map[int64]bool{}
	var out []time.Time
	for _, ch := range d.changes {
		for _, c := range ch {
			if c.at.After(from) && c.at.Before(cutoff) && !seen[c.at.UnixNano()] {
				seen[c.at.UnixNano()] = true
				out = append(out, c.at)
			}
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Before(out[b]) })
	return out
}

// stateAt is the deal as it stood once every change at or before t applied.
func (d *slipDeal) stateAt(t time.Time) slipState {
	s := d.current
	if v, ok := d.valueAt("stage", t); ok {
		s.stage, _ = v.(string)
	}
	if v, ok := d.valueAt("amount", t); ok {
		s.amount = jsonFloat(v)
	}
	if v, ok := d.valueAt("currency", t); ok {
		s.currency, _ = v.(string)
	}
	if v, ok := d.valueAt("close_date", t); ok {
		s.close, _ = v.(string)
	}
	return s
}

// valueAt replays one field: the latest change at or before t gives its "to";
// with none, the first later change gives its "from"; with no changes at all,
// ok is false and the current value stands.
func (d *slipDeal) valueAt(field string, t time.Time) (any, bool) {
	ch := d.changes[field]
	if len(ch) == 0 {
		return nil, false
	}
	var last *slipChange
	for i := range ch {
		if ch[i].at.After(t) {
			break
		}
		last = &ch[i]
	}
	if last != nil {
		return last.to, true
	}
	return ch[0].from, true
}

func jsonFloat(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case json.Number:
		f, _ := n.Float64()
		return f
	}
	return 0
}
