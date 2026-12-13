package inverter

import (
	"context"
	"errors"
	"math"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/evcc-io/rct"

	"rct-collector/internal/logger"
)

// fakeInverter answers logger WRITE requests with canned data. drop decides per request whether
// the reply is withheld; junk is sent before every reply.
type fakeInverter struct {
	ln       net.Listener
	mu       sync.Mutex
	requests int
	drop     func(n int) bool
	junk     []byte
	payload  []logger.Entry
	connC    chan net.Conn
}

func newFake(t *testing.T) *fakeInverter {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeInverter{ln: ln, connC: make(chan net.Conn, 1), payload: []logger.Entry{{Time: time.Date(2026, 3, 1, 23, 59, 59, 0, time.UTC), Value: 42}}}
	t.Cleanup(func() { ln.Close() })
	go f.serve()
	return f
}

func (f *fakeInverter) addr() string { return f.ln.Addr().String() }

func (f *fakeInverter) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
}

func (f *fakeInverter) serve() {
	conn, err := f.ln.Accept()
	if err != nil {
		return
	}
	defer conn.Close()
	f.connC <- conn
	bytesC := make(chan byte, 4096)
	dgC := make(chan *rct.Datagram, 16)
	go rct.ParseStream(context.Background(), bytesC, dgC)
	go func() {
		defer close(bytesC)
		buf := make([]byte, 1024)
		for {
			n, err := conn.Read(buf)
			for _, b := range buf[:n] {
				bytesC <- b
			}
			if err != nil {
				return
			}
		}
	}()
	for dg := range dgC {
		if dg.Cmd != rct.Write || len(dg.Data) != 4 {
			continue
		}
		f.mu.Lock()
		f.requests++
		n := f.requests
		f.mu.Unlock()
		if f.drop != nil && f.drop(n) {
			continue
		}
		conn.Write(f.junk)
		conn.Write(longResponse(uint32(dg.Id), dg.Data, f.payload))
	}
}

func longResponse(oid uint32, echo []byte, entries []logger.Entry) []byte {
	data := append([]byte(nil), echo...)
	for _, e := range entries {
		ts := uint32(e.Time.Unix())
		data = append(data, byte(ts>>24), byte(ts>>16), byte(ts>>8), byte(ts))
		v := math.Float32bits(e.Value)
		data = append(data, byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
	}
	var b rct.DatagramBuilder
	b.Reset()
	b.WriteByteUnescapedNoCRC(0x2b)
	b.WriteByte(byte(rct.LongResponse))
	length := len(data) + 4
	b.WriteByte(byte(length >> 8))
	b.WriteByte(byte(length))
	for _, x := range []byte{byte(oid >> 24), byte(oid >> 16), byte(oid >> 8), byte(oid)} {
		b.WriteByte(x)
	}
	for _, x := range data {
		b.WriteByte(x)
	}
	b.WriteCRC()
	return b.Bytes()
}

var series = logger.ByResolution(logger.Day)[0]

func dial(t *testing.T, f *fakeInverter, opt Options) *Client {
	t.Helper()
	c, err := Dial(context.Background(), f.addr(), opt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func TestFetchRetriesAfterDroppedReply(t *testing.T) {
	f := newFake(t)
	f.drop = func(n int) bool { return n <= 2 }
	c := dial(t, f, Options{RequestTimeout: 300 * time.Millisecond})
	entries, err := c.Fetch(context.Background(), series, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Value != 42 {
		t.Fatalf("entries = %v", entries)
	}
	if f.count() != 3 {
		t.Fatalf("%d requests, want 3", f.count())
	}
}

func TestFetchGivesUp(t *testing.T) {
	f := newFake(t)
	f.drop = func(int) bool { return true }
	c := dial(t, f, Options{RequestTimeout: 50 * time.Millisecond, Attempts: 3})
	_, err := c.Fetch(context.Background(), series, time.Now())
	if !errors.Is(err, ErrNoResponse) {
		t.Fatalf("err = %v", err)
	}
	if f.count() != 3 {
		t.Fatalf("%d requests, want 3", f.count())
	}
}

func TestFetchResyncsAfterJunk(t *testing.T) {
	f := newFake(t)
	// junk with a stray start byte and a truncated frame header
	f.junk = []byte{0x00, 0x00, 0x2b, 0x06, 0x00, 0x2b, 0x01}
	c := dial(t, f, Options{RequestTimeout: 500 * time.Millisecond})
	if _, err := c.Fetch(context.Background(), series, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Fetch(context.Background(), series, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
}

func TestFetchReportsClosedConnection(t *testing.T) {
	f := newFake(t)
	c := dial(t, f, Options{RequestTimeout: 5 * time.Second})
	(<-f.connC).Close()
	start := time.Now()
	for range 2 {
		if _, err := c.Fetch(context.Background(), series, time.Now()); err == nil || errors.Is(err, ErrNoResponse) {
			t.Fatalf("err = %v, want connection error", err)
		}
	}
	if time.Since(start) > time.Second {
		t.Fatal("connection loss not detected promptly")
	}
}
