// Package inverter is a client for the history (logger) data of an RCT Power inverter.
package inverter

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/evcc-io/rct"

	"rct-collector/internal/logger"
)

// Options tune the request behaviour. Zero values select the defaults.
type Options struct {
	DialTimeout    time.Duration // default 5s
	RequestTimeout time.Duration // per attempt, default 5s
	Attempts       int           // per request, default 10
}

func (o Options) withDefaults() Options {
	if o.DialTimeout == 0 {
		o.DialTimeout = 5 * time.Second
	}
	if o.RequestTimeout == 0 {
		o.RequestTimeout = 5 * time.Second
	}
	if o.Attempts == 0 {
		o.Attempts = 10
	}
	return o
}

// ErrNoResponse is returned when all attempts of a request timed out.
var ErrNoResponse = errors.New("inverter did not respond")

// Client holds the single connection to the inverter. The inverter does not
// cope with several concurrent clients, so requests are strictly sequential
// and a Client must not be used from several goroutines.
type Client struct {
	opt    Options
	conn   net.Conn
	dgC    chan *rct.Datagram
	readEr chan error
	connEr error // sticky: set once the connection broke
	stats  Stats
	cancel context.CancelFunc
}

// Stats counts what happened on the connection.
type Stats struct {
	Attempts int // requests sent, including retries
	Timeouts int // attempts that got no reply
}

// Stats returns the request statistics so far.
func (c *Client) Stats() Stats { return c.stats }

// Dial connects to the inverter at addr (host:port).
func Dial(ctx context.Context, addr string, opt Options) (*Client, error) {
	opt = opt.withDefaults()
	d := net.Dialer{Timeout: opt.DialTimeout}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(ctx)
	c := &Client{
		opt:    opt,
		conn:   conn,
		dgC:    make(chan *rct.Datagram, 256),
		readEr: make(chan error, 1),
		cancel: cancel,
	}
	bytesC := make(chan byte, 4096)
	go rct.ParseStream(ctx, bytesC, c.dgC)
	go c.read(ctx, bytesC)
	return c, nil
}

func (c *Client) read(ctx context.Context, out chan<- byte) {
	defer close(out)
	buf := make([]byte, 4096)
	for {
		n, err := c.conn.Read(buf)
		for _, b := range buf[:n] {
			select {
			case out <- b:
			case <-ctx.Done():
				return
			}
		}
		if err != nil {
			c.readEr <- err
			return
		}
	}
}

// Close closes the connection.
func (c *Client) Close() error {
	c.cancel()
	return c.conn.Close()
}

// Fetch asks the series for entries up to t and returns them oldest first.
// Requests are retried because the inverter drops about one in five.
func (c *Client) Fetch(ctx context.Context, s logger.Series, t time.Time) ([]logger.Entry, error) {
	var lastErr error = ErrNoResponse
	for range c.opt.Attempts {
		entries, err := c.fetchOnce(ctx, s, t)
		if err == nil {
			return entries, nil
		}
		if !errors.Is(err, ErrNoResponse) {
			return nil, err
		}
		lastErr = err
	}
	return nil, fmt.Errorf("%s at %s: %w", s, t.UTC().Format(time.RFC3339), lastErr)
}

func (c *Client) fetchOnce(ctx context.Context, s logger.Series, t time.Time) ([]logger.Entry, error) {
	if c.connEr != nil {
		return nil, c.connEr
	}
	c.stats.Attempts++
	var b rct.DatagramBuilder
	b.Build(&rct.Datagram{Cmd: rct.Write, Id: rct.Identifier(s.OID), Data: logger.RequestData(t)})
	_ = c.conn.SetWriteDeadline(time.Now().Add(c.opt.RequestTimeout))
	if _, err := c.conn.Write(b.Bytes()); err != nil {
		return nil, fmt.Errorf("send: %w", err)
	}

	timeout := time.NewTimer(c.opt.RequestTimeout)
	defer timeout.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timeout.C:
			c.stats.Timeouts++
			return nil, ErrNoResponse
		case err := <-c.readEr:
			c.connEr = fmt.Errorf("connection lost: %w", err)
			return nil, c.connEr
		case dg := <-c.dgC:
			// Skip the periodic snapshot, late replies of earlier requests
			// and anything that does not echo our timestamp.
			if dg.Cmd != rct.LongResponse || uint32(dg.Id) != s.OID {
				continue
			}
			echo, entries, err := logger.Decode(dg.Data)
			if err != nil || !echo.Equal(t.Truncate(time.Second)) {
				continue
			}
			return entries, nil
		}
	}
}
