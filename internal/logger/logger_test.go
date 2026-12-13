package logger

import (
	"context"
	"encoding/binary"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/evcc-io/rct"
)

// syntheticStream builds the long responses an inverter sends for every catalog series, as a
// raw byte stream with the real framing (long frames, escaping, CRC). Entries are newest first
// and include a duplicate stamp and a year-2000 placeholder, like the real replies.
func syntheticStream() []byte {
	var out []byte
	var b rct.DatagramBuilder
	for i, s := range catalog {
		echo := time.Date(2026, 5, 20, 23, 59, 59, 0, time.UTC)
		data := RequestData(echo)
		put := func(ts time.Time, v float32) {
			data = binary.BigEndian.AppendUint32(data, uint32(ts.Unix()))
			data = binary.BigEndian.AppendUint32(data, math.Float32bits(v))
		}
		for n := 0; n < 5; n++ {
			var ts time.Time
			switch s.Resolution {
			case Minutes:
				ts = echo.Add(-time.Duration(n)*5*time.Minute - 59*time.Second)
			case Day:
				ts = echo.AddDate(0, 0, -n-1)
			case Month:
				ts = time.Date(2026, time.Month(5-n), 1, 23, 59, 59, 0, time.UTC)
			case Year:
				ts = time.Date(2026-n, 1, 1, 23, 59, 59, 0, time.UTC)
			}
			put(ts, float32(1000*(i+1)+n))
			if n == 0 {
				put(ts, 0) // duplicate stamp, older in the payload: must lose
			}
		}
		put(time.Date(2000, 1, 2, 23, 59, 59, 0, time.UTC), 0)

		b.Reset()
		b.WriteByteUnescapedNoCRC(0x2b)
		b.WriteByte(byte(rct.LongResponse))
		b.WriteByte(byte((len(data) + 4) >> 8))
		b.WriteByte(byte(len(data) + 4))
		for _, c := range binary.BigEndian.AppendUint32(nil, s.OID) {
			b.WriteByte(c)
		}
		for _, c := range data {
			b.WriteByte(c)
		}
		b.WriteCRC()
		out = append(out, b.Bytes()...)
		out = append(out, 0) // padding between frames
	}
	return out
}

// fixtureResponses parses the synthetic stream and returns its long responses keyed by OID.
func fixtureResponses(t *testing.T) map[uint32][]*rct.Datagram {
	t.Helper()
	b := syntheticStream()
	buf := make(chan byte, len(b))
	for _, c := range b {
		buf <- c
	}
	close(buf)
	dgC := make(chan *rct.Datagram, 4096)
	rct.ParseStream(context.Background(), buf, dgC)
	close(dgC)

	out := map[uint32][]*rct.Datagram{}
	for dg := range dgC {
		if dg.Cmd == rct.LongResponse {
			out[uint32(dg.Id)] = append(out[uint32(dg.Id)], dg)
		}
	}
	return out
}

func TestCatalogHasUniqueOIDs(t *testing.T) {
	if len(catalog) != 26 {
		t.Fatalf("catalog has %d series, want 26", len(catalog))
	}
	seen := map[uint32]Series{}
	for _, s := range catalog {
		if o, dup := seen[s.OID]; dup {
			t.Errorf("%s and %s share OID %08X", s, o, s.OID)
		}
		seen[s.OID] = s
	}
}

func TestDecodeStream(t *testing.T) {
	resp := fixtureResponses(t)
	for _, s := range catalog {
		if len(resp[s.OID]) != 1 {
			t.Fatalf("%s: %d responses parsed, want 1", s, len(resp[s.OID]))
		}
		dg := resp[s.OID][0]
		echo, entries, err := Decode(dg.Data)
		if err != nil {
			t.Fatalf("%s: %v", s, err)
		}
		if len(entries) != 5 {
			t.Fatalf("%s: %d entries, want 5 (placeholder dropped, duplicate merged)", s, len(entries))
		}
		if !echo.Equal(time.Date(2026, 5, 20, 23, 59, 59, 0, time.UTC)) {
			t.Errorf("%s: echo %v", s, echo)
		}
		if got := entries[len(entries)-1].Value; got != float32(1000*(slices.Index(catalog, s)+1)) {
			t.Errorf("%s: newest value %v, duplicate did not lose", s, got)
		}
		for i := 1; i < len(entries); i++ {
			if !entries[i].Time.After(entries[i-1].Time) {
				t.Fatalf("%s: entries not strictly ascending at %d", s, i)
			}
		}
	}
}

func TestDecodeRejectsBadLength(t *testing.T) {
	for _, n := range []int{0, 3, 5, 13} {
		if _, _, err := Decode(make([]byte, n)); err == nil {
			t.Errorf("length %d accepted", n)
		}
	}
}

func TestDecodeDropsPlaceholdersAndDuplicates(t *testing.T) {
	entry := func(ts time.Time, v float32) []byte {
		b := binary.BigEndian.AppendUint32(nil, uint32(ts.Unix()))
		return binary.BigEndian.AppendUint32(b, math.Float32bits(v))
	}
	d1 := time.Date(2026, 5, 20, 23, 59, 59, 0, time.UTC)
	d0 := d1.AddDate(0, 0, -1)
	// newest first: duplicate d1 (first one wins), d0, placeholder
	data := RequestData(d1)
	data = append(data, entry(d1, 2)...)
	data = append(data, entry(d1, 1)...)
	data = append(data, entry(d0, 3)...)
	data = append(data, entry(time.Date(2000, 1, 2, 23, 59, 59, 0, time.UTC), 0)...)
	_, entries, err := Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	want := []Entry{{d0, 3}, {d1, 2}}
	if !slices.Equal(entries, want) {
		t.Fatalf("got %v, want %v", entries, want)
	}
}

func TestRequestDataRoundTrip(t *testing.T) {
	ts := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	data := append(RequestData(ts), binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, uint32(ts.Unix())), 0)...)
	echo, entries, err := Decode(data)
	if err != nil || !echo.Equal(ts) || len(entries) != 1 {
		t.Fatalf("echo=%v entries=%v err=%v", echo, entries, err)
	}
}
