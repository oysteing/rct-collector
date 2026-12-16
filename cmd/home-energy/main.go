// Command home-energy collects home energy data into a PostgreSQL database.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"time"

	"home-energy/internal/inverter"
	"home-energy/internal/logger"
	"home-energy/internal/store"
	"home-energy/internal/syncer"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	var err error
	switch os.Args[1] {
	case "inverter":
		err = runInverter(ctx, os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		log.Fatal(err)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: home-energy inverter sync|probe [flags]")
	os.Exit(2)
}

func runInverter(ctx context.Context, args []string) error {
	if len(args) < 1 {
		usage()
	}
	switch args[0] {
	case "probe":
		return probe(ctx, args[1:])
	case "sync":
		return runSync(ctx, args[1:])
	}
	usage()
	return nil
}

// probe fetches history series read-only and prints a summary. With -loops it repeats the
// whole set, which is how the connection is checked while another client (EVCC) is active.
func probe(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("probe", flag.ExitOnError)
	addr := fs.String("addr", "192.168.1.100:8899", "inverter host:port")
	names := fs.String("series", "", "comma separated series (e.g. day_eload,minutes_soc); default all")
	back := fs.Duration("back", 0, "request data up to this long ago")
	loops := fs.Int("loops", 1, "repeat the whole set this many times")
	pause := fs.Duration("pause", 0, "pause between loops")
	fs.Parse(args)

	var series []logger.Series
	for _, s := range logger.All() {
		if *names == "" || strings.Contains(","+*names+",", ","+s.String()+",") {
			series = append(series, s)
		}
	}
	if len(series) == 0 {
		return fmt.Errorf("no series matches %q", *names)
	}

	c, err := inverter.Dial(ctx, *addr, inverter.Options{})
	if err != nil {
		return err
	}
	defer c.Close()

	failed := 0
	for loop := range *loops {
		if loop > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(*pause):
			}
		}
		t := time.Now().Add(-*back)
		for _, s := range series {
			start := time.Now()
			entries, err := c.Fetch(ctx, s, t)
			if err != nil {
				failed++
				fmt.Printf("%-22s FAILED after %s: %v\n", s, time.Since(start).Round(time.Millisecond), err)
				continue
			}
			line := fmt.Sprintf("%-22s %3d entries in %-6s", s, len(entries), time.Since(start).Round(time.Millisecond))
			if n := len(entries); n > 0 {
				line += fmt.Sprintf(" %s .. %s  last=%g", entries[0].Time.Format("2006-01-02 15:04"), entries[n-1].Time.Format("2006-01-02 15:04"), entries[n-1].Value)
			}
			fmt.Println(line)
		}
	}
	st := c.Stats()
	fmt.Printf("attempts=%d timeouts=%d failed_requests=%d\n", st.Attempts, st.Timeouts, failed)
	return nil
}

// runSync copies the inverter history into PostgreSQL and exits. Run it daily.
func runSync(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("sync", flag.ExitOnError)
	addr := fs.String("addr", envOr("RCT_ADDR", "192.168.1.100:8899"), "inverter host:port (env RCT_ADDR)")
	dsn := fs.String("dsn", os.Getenv("RCT_DSN"), "PostgreSQL connection string (env RCT_DSN)")
	horizon := fs.Duration("minutes-horizon", 60*24*time.Hour, "how far back to backfill the 5-minute series")
	fs.Parse(args)
	if *dsn == "" {
		return fmt.Errorf("no database: set -dsn or RCT_DSN")
	}

	db, err := store.Open(ctx, *dsn)
	if err != nil {
		return err
	}
	defer db.Close()

	c, err := inverter.Dial(ctx, *addr, inverter.Options{})
	if err != nil {
		return err
	}
	defer c.Close()

	start := time.Now()
	err = syncer.Run(ctx, c, db, syncer.Config{MinutesHorizon: *horizon})
	st := c.Stats()
	log.Printf("done in %s: %d requests, %d timeouts", time.Since(start).Round(time.Second), st.Attempts, st.Timeouts)
	return err
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
