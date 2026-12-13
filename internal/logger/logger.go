// Package logger describes the inverter's logger.* history series and decodes their payload.
package logger

import (
	"encoding/binary"
	"fmt"
	"math"
	"sort"
	"time"
)

// Resolution is the time resolution of a logger series.
type Resolution string

const (
	Minutes Resolution = "minutes" // 5 minute steps, one UTC day per request
	Day     Resolution = "day"
	Month   Resolution = "month"
	Year    Resolution = "year"
)

// Series identifies one logger.<resolution>_<quantity>_log_ts object.
type Series struct {
	Resolution Resolution
	Quantity   string
	OID        uint32
}

func (s Series) String() string { return string(s.Resolution) + "_" + s.Quantity }

// All returns every series the collector fetches.
func All() []Series { return append([]Series(nil), catalog...) }

// ByResolution returns the series with the given resolution.
func ByResolution(r Resolution) []Series {
	var out []Series
	for _, s := range catalog {
		if s.Resolution == r {
			out = append(out, s)
		}
	}
	return out
}

// Entry is one timestamped value of a series.
type Entry struct {
	Time  time.Time // UTC
	Value float32
}

// minValidTime filters the 2000-01-0x placeholder entries the inverter
// returns for periods without data.
var minValidTime = time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC)

// Decode parses a LONG_RESPONSE payload: a 4-byte echo of the requested
// timestamp followed by (uint32 unix time, float32 value) pairs, newest first.
// It returns the entries sorted oldest first. Placeholder entries are dropped,
// and if a timestamp occurs several times the entry that comes first in the
// payload (the newest one) wins.
func Decode(data []byte) (echo time.Time, entries []Entry, err error) {
	if len(data) < 4 || (len(data)-4)%8 != 0 {
		return echo, nil, fmt.Errorf("logger payload has invalid length %d", len(data))
	}
	echo = time.Unix(int64(binary.BigEndian.Uint32(data)), 0).UTC()
	n := (len(data) - 4) / 8
	seen := make(map[time.Time]bool, n)
	entries = make([]Entry, 0, n)
	for i := range n {
		p := data[4+8*i:]
		t := time.Unix(int64(binary.BigEndian.Uint32(p)), 0).UTC()
		if t.Before(minValidTime) || seen[t] {
			continue
		}
		seen[t] = true
		entries = append(entries, Entry{Time: t, Value: math.Float32frombits(binary.BigEndian.Uint32(p[4:]))})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Time.Before(entries[j].Time) })
	return echo, entries, nil
}

// RequestData is the WRITE payload that asks a series for data up to t.
func RequestData(t time.Time) []byte {
	return binary.BigEndian.AppendUint32(nil, uint32(t.Unix()))
}
