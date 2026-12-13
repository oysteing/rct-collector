package syncer

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"rct-collector/internal/logger"
)

var installed = time.Date(2025, 10, 15, 0, 0, 0, 0, time.UTC)

func ymd(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

// fakeInverter generates plausible logger data: a constant value per entry, so duplicates and
// holes are easy to spot. It mimics the real quirks: day entries are stamped 23:59:59 UTC and
// do not include the current day, minutes cover one UTC day up to the requested time, and
// at most 288 day entries are returned per request.
type fakeInverter struct {
	now      time.Time
	requests []string
	failDay  time.Time   // minutes requests for this UTC day fail
	deadAt   []time.Time // minutes requests with exactly one of these stamps get no reply
}

func (f *fakeInverter) Fetch(_ context.Context, s logger.Series, t time.Time) ([]logger.Entry, error) {
	f.requests = append(f.requests, fmt.Sprintf("%s@%s", s, t.UTC().Format(time.RFC3339)))
	t = t.UTC()
	var out []logger.Entry
	switch s.Resolution {
	case logger.Minutes:
		if slices.ContainsFunc(f.deadAt, t.Equal) {
			return nil, errors.New("no response")
		}
		if !f.failDay.IsZero() && truncateDay(t).Equal(f.failDay) {
			return nil, errors.New("no response")
		}
		for e := truncateDay(t); !e.After(t); e = e.Add(5 * time.Minute) {
			if !e.Before(installed) && !e.Before(f.now.AddDate(0, 0, -75)) {
				out = append(out, logger.Entry{Time: e, Value: 1})
			}
		}
		// A response holds at most 287 entries; the oldest are dropped, so a full day misses 00:00.
		if len(out) > 287 {
			out = out[len(out)-287:]
		}
	case logger.Day:
		last := truncateDay(t).AddDate(0, 0, -1)
		for d := last; len(out) < 288 && !d.Before(installed); d = d.AddDate(0, 0, -1) {
			out = append([]logger.Entry{{Time: d.Add(24*time.Hour - time.Second), Value: 10}}, out...)
		}
	case logger.Month:
		for m := ymd(installed.Year(), installed.Month(), 1); !m.After(t); m = m.AddDate(0, 1, 0) {
			out = append(out, logger.Entry{Time: m.Add(24*time.Hour - time.Second), Value: 300})
		}
	case logger.Year:
		for y := installed.Year(); y <= t.Year(); y++ {
			out = append(out, logger.Entry{Time: ymd(y, 1, 1).Add(24*time.Hour - time.Second), Value: 3000})
		}
	}
	return out, nil
}

type memStore struct {
	data map[string]map[time.Time]float32
}

func newMemStore() *memStore { return &memStore{data: map[string]map[time.Time]float32{}} }

func (m *memStore) Upsert(_ context.Context, s logger.Series, entries []logger.Entry) error {
	if m.data[s.String()] == nil {
		m.data[s.String()] = map[time.Time]float32{}
	}
	for _, e := range entries {
		m.data[s.String()][e.Time] = e.Value
	}
	return nil
}

func (m *memStore) Latest(_ context.Context, s logger.Series) (t time.Time, ok bool, err error) {
	for ts := range m.data[s.String()] {
		if ts.After(t) {
			t, ok = ts, true
		}
	}
	return
}

func (m *memStore) count(name string) int { return len(m.data[name]) }

func run(t *testing.T, f *fakeInverter, st *memStore) error {
	t.Helper()
	return Run(context.Background(), f, st, Config{Now: func() time.Time { return f.now }, Logf: func(string, ...any) {}})
}

func TestFirstInstallPagesDaysAndLimitsMinutes(t *testing.T) {
	f := &fakeInverter{now: time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)}
	st := newMemStore()
	if err := run(t, f, st); err != nil {
		t.Fatal(err)
	}
	wantDays := int(ymd(2026, 12, 13).Sub(installed).Hours() / 24)
	if wantDays <= 288 {
		t.Fatal("test needs more days than one page")
	}
	if got := st.count("day_eload"); got != wantDays {
		t.Errorf("day_eload has %d entries, want %d", got, wantDays)
	}
	if got := st.count("month_eload"); got != 15 {
		t.Errorf("month_eload has %d entries, want 15", got)
	}
	if got := st.count("year_eload"); got != 2 {
		t.Errorf("year_eload has %d entries, want 2", got)
	}
	// 60 days horizon: Oct 14 .. Dec 13 (partial) at 5 minutes
	first, _ := st.firstLast("minutes_soc")
	if want := ymd(2026, 12, 13).AddDate(0, 0, -60); !first.Equal(want) {
		t.Errorf("first minutes entry %v, want %v", first, want)
	}
}

func (m *memStore) firstLast(name string) (first, last time.Time) {
	for ts := range m.data[name] {
		if first.IsZero() || ts.Before(first) {
			first = ts
		}
		if ts.After(last) {
			last = ts
		}
	}
	return
}

func TestRerunIsIdempotent(t *testing.T) {
	f := &fakeInverter{now: time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)}
	st := newMemStore()
	if err := run(t, f, st); err != nil {
		t.Fatal(err)
	}
	before := map[string]int{}
	for k := range st.data {
		before[k] = st.count(k)
	}
	f.requests = nil
	f.now = f.now.Add(time.Hour)
	if err := run(t, f, st); err != nil {
		t.Fatal(err)
	}
	for k, n := range before {
		if strings.HasPrefix(k, "minutes") {
			continue // an hour later has new entries
		}
		if st.count(k) != n {
			t.Errorf("%s changed from %d to %d entries", k, n, st.count(k))
		}
	}
	// Incremental run: the day series is not paged again.
	days := 0
	for _, r := range f.requests {
		if strings.HasPrefix(r, "day_") {
			days++
		}
	}
	if days != 6 {
		t.Errorf("%d day requests, want one per series", days)
	}
}

func TestMinutesGapIsBackfilledWithoutHoles(t *testing.T) {
	f := &fakeInverter{now: time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)}
	st := newMemStore()
	if err := run(t, f, st); err != nil {
		t.Fatal(err)
	}
	f.now = time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)
	if err := run(t, f, st); err != nil {
		t.Fatal(err)
	}
	assertContinuous(t, st, "minutes_soc", 5*time.Minute)
	if _, ok := st.data["minutes_soc"][ymd(2026, 12, 5)]; !ok {
		t.Error("00:00 sample of a full day is missing")
	}
	if _, last := st.firstLast("minutes_soc"); !last.Equal(f.now.Truncate(5 * time.Minute)) {
		t.Errorf("last minutes entry %v, want %v", last, f.now.Truncate(5*time.Minute))
	}
}

func TestFailedDayStopsSeriesWithoutHole(t *testing.T) {
	f := &fakeInverter{now: time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC), failDay: ymd(2026, 12, 8)}
	st := newMemStore()
	err := run(t, f, st)
	if err == nil {
		t.Fatal("want error")
	}
	// other series still synced
	if st.count("day_eload") == 0 {
		t.Error("day series skipped after minutes failure")
	}
	assertContinuous(t, st, "minutes_soc", 5*time.Minute)
	if _, last := st.firstLast("minutes_soc"); !last.Before(f.failDay) {
		t.Errorf("minutes continued past the failed day: %v", last)
	}

	// Recovery.
	f.failDay = time.Time{}
	if err := run(t, f, st); err != nil {
		t.Fatal(err)
	}
	assertContinuous(t, st, "minutes_soc", 5*time.Minute)
	if _, last := st.firstLast("minutes_soc"); !last.Equal(f.now.Truncate(5 * time.Minute)) {
		t.Errorf("did not recover: last %v", last)
	}
}

func assertContinuous(t *testing.T, st *memStore, name string, step time.Duration) {
	t.Helper()
	first, last := st.firstLast(name)
	for ts := first; !ts.After(last); ts = ts.Add(step) {
		if _, ok := st.data[name][ts]; !ok {
			t.Fatalf("%s: hole at %v", name, ts)
		}
	}
}

func TestCleanZeroesDenormals(t *testing.T) {
	in := []logger.Entry{{Value: 6e-45}, {Value: -2.1e-43}, {Value: 1.5}}
	out := clean(in)
	if out[0].Value != 0 || out[1].Value != 0 || out[2].Value != 1.5 {
		t.Fatalf("clean = %v", out)
	}
}

func TestEndOfDayStampFallback(t *testing.T) {
	f := &fakeInverter{now: time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC), deadAt: []time.Time{time.Date(2026, 12, 8, 23, 55, 0, 0, time.UTC), time.Date(2026, 12, 9, 0, 2, 0, 0, time.UTC), time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)}}
	st := newMemStore()
	if err := run(t, f, st); err != nil {
		t.Fatal(err)
	}
	assertContinuous(t, st, "minutes_soc", 5*time.Minute)
	if _, last := st.firstLast("minutes_soc"); !last.Equal(f.now.Truncate(5 * time.Minute)) {
		t.Errorf("series stopped early: last %v", last)
	}
}
