// Package syncer copies the inverter's logger history into a Store.
package syncer

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"time"

	"rct-collector/internal/logger"
)

// Fetcher retrieves series entries up to t, oldest first.
type Fetcher interface {
	Fetch(ctx context.Context, s logger.Series, t time.Time) ([]logger.Entry, error)
}

// Store persists entries idempotently: writing the same series and time again overwrites.
type Store interface {
	Upsert(ctx context.Context, s logger.Series, entries []logger.Entry) error
	// Latest returns the newest stored time of the series.
	Latest(ctx context.Context, s logger.Series) (t time.Time, ok bool, err error)
}

// Config tunes a sync run.
type Config struct {
	// MinutesHorizon limits how far back the 5-minute series are backfilled; the inverter
	// keeps about 60-90 days. Older gaps are only covered by the daily series.
	MinutesHorizon time.Duration // default 60 days
	// MaxDayPages bounds paging back through the day series (288 days per page).
	MaxDayPages int // default 20
	Now         func() time.Time
	Logf        func(format string, args ...any)
}

func (c Config) withDefaults() Config {
	if c.MinutesHorizon == 0 {
		c.MinutesHorizon = 60 * 24 * time.Hour
	}
	if c.MaxDayPages == 0 {
		c.MaxDayPages = 20
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Logf == nil {
		c.Logf = log.Printf
	}
	return c
}

// Run syncs all series. A failing series does not stop the others; the errors are joined.
// Progress made before a failure is kept, so the next run continues from there.
func Run(ctx context.Context, f Fetcher, st Store, cfg Config) error {
	cfg = cfg.withDefaults()
	var errs []error
	for _, res := range []logger.Resolution{logger.Year, logger.Month, logger.Day, logger.Minutes} {
		for _, s := range logger.ByResolution(res) {
			if ctx.Err() != nil {
				return errors.Join(append(errs, ctx.Err())...)
			}
			var err error
			switch res {
			case logger.Minutes:
				err = syncMinutes(ctx, f, st, s, cfg)
			case logger.Day:
				err = syncDays(ctx, f, st, s, cfg)
			default:
				err = syncSnapshot(ctx, f, st, s, cfg)
			}
			if err != nil {
				cfg.Logf("%s: %v", s, err)
				errs = append(errs, fmt.Errorf("%s: %w", s, err))
			}
		}
	}
	return errors.Join(errs...)
}

// syncSnapshot handles the month and year series: one request returns the whole history,
// including the current, partial period, which later runs overwrite.
func syncSnapshot(ctx context.Context, f Fetcher, st Store, s logger.Series, cfg Config) error {
	entries, err := f.Fetch(ctx, s, cfg.Now())
	if err != nil {
		return err
	}
	cfg.Logf("%s: %d entries", s, len(entries))
	return st.Upsert(ctx, s, clean(entries))
}

// syncDays pages back through the day series until it reaches data that is already stored,
// or the inverter has nothing older.
func syncDays(ctx context.Context, f Fetcher, st Store, s logger.Series, cfg Config) error {
	latest, have, err := st.Latest(ctx, s)
	if err != nil {
		return err
	}
	t := cfg.Now()
	for range cfg.MaxDayPages {
		entries, err := f.Fetch(ctx, s, t)
		if err != nil {
			return err
		}
		entries = clean(entries)
		if len(entries) == 0 {
			return nil
		}
		if err := st.Upsert(ctx, s, entries); err != nil {
			return err
		}
		oldest := entries[0].Time
		cfg.Logf("%s: %d entries back to %s", s, len(entries), oldest.Format("2006-01-02"))
		// Entries are daily; stop once the page reaches the stored range.
		if have && !oldest.After(latest) {
			return nil
		}
		next := oldest.Add(-time.Second)
		if !next.Before(t) {
			return nil
		}
		t = next
	}
	return nil
}

// syncMinutes fetches every UTC day from the last stored one (or the horizon on first run) to
// today. It stops at the first failed day so the stored range never has a hole.
func syncMinutes(ctx context.Context, f Fetcher, st Store, s logger.Series, cfg Config) error {
	now := cfg.Now().UTC()
	start := truncateDay(now.Add(-cfg.MinutesHorizon))
	latest, have, err := st.Latest(ctx, s)
	if err != nil {
		return err
	}
	if have && truncateDay(latest).After(start) {
		start = truncateDay(latest)
	}
	n := 0
	for day := start; !day.After(now); day = day.AddDate(0, 0, 1) {
		// The inverter sometimes never answers one particular stamp for a given day (seen at
		// 23:59:59, 23:55 and 00:00:00), so try several; they return the same entries.
		entries, err := fetchAny(ctx, f, s, day, now, 23*time.Hour+55*time.Minute, 24*time.Hour-time.Second, 23*time.Hour+50*time.Minute, 23*time.Hour+45*time.Minute)
		if err != nil {
			return fmt.Errorf("day %s: %w", day.Format("2006-01-02"), err)
		}
		// The response is the requested day only, but guard against stragglers from other days.
		var dayEntries []logger.Entry
		for _, e := range clean(entries) {
			if truncateDay(e.Time).Equal(day) {
				dayEntries = append(dayEntries, e)
			}
		}
		// A response holds at most 287 entries and drops the oldest, so a full day lacks its
		// 00:00 sample; that one is returned for a request made at 00:00.
		if len(dayEntries) > 0 && dayEntries[0].Time.After(day) {
			first, err := fetchAny(ctx, f, s, day, now, 2*time.Minute, 0, time.Second)
			if err != nil {
				return fmt.Errorf("day %s: %w", day.Format("2006-01-02"), err)
			}
			for _, e := range clean(first) {
				if e.Time.Equal(day) {
					dayEntries = append([]logger.Entry{e}, dayEntries...)
				}
			}
		}
		if err := st.Upsert(ctx, s, dayEntries); err != nil {
			return err
		}
		n += len(dayEntries)
	}
	cfg.Logf("%s: %d entries from %s", s, n, start.Format("2006-01-02"))
	return nil
}

func truncateDay(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// clean zeroes the float noise the inverter reports for "nothing" (denormals like 6e-45)
// and drops non-finite values.
func clean(entries []logger.Entry) []logger.Entry {
	out := entries[:0:0]
	for _, e := range entries {
		v := float64(e.Value)
		if math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		if math.Abs(v) < 1e-20 {
			e.Value = 0
		}
		out = append(out, e)
	}
	return out
}

// fetchAny requests day+offset for each offset in turn until one is answered. Stamps in the
// future are clamped to now, which ends the attempts.
func fetchAny(ctx context.Context, f Fetcher, s logger.Series, day, now time.Time, offsets ...time.Duration) ([]logger.Entry, error) {
	var err error
	for _, off := range offsets {
		t := day.Add(off)
		if t.After(now) {
			t = now
		}
		var entries []logger.Entry
		if entries, err = f.Fetch(ctx, s, t); err == nil {
			return entries, nil
		}
		if ctx.Err() != nil || t.Equal(now) {
			break
		}
	}
	return nil, err
}
