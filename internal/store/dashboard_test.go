package store

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"rct-collector/internal/logger"
)

type dashboard struct {
	Panels []struct {
		Title   string `json:"title"`
		Targets []struct {
			RawSQL string `json:"rawSql"`
		} `json:"targets"`
	} `json:"panels"`
}

// TestDashboardQueriesRun executes every query of the Grafana dashboard against the schema,
// with the time macros replaced, and checks that the queries run and return rows.
func TestDashboardQueriesRun(t *testing.T) {
	ctx := context.Background()
	files, err := filepath.Glob("../../grafana/*.json")
	if err != nil || len(files) < 2 {
		t.Fatalf("dashboards: %v %v", files, err)
	}

	st, err := Open(ctx, testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Now().UTC()
	for _, res := range []logger.Resolution{logger.Day, logger.Month, logger.Year} {
		for _, s := range logger.ByResolution(res) {
			var entries []logger.Entry
			count := map[logger.Resolution]int{logger.Day: 400, logger.Month: 48, logger.Year: 4}[res]
			for i := range count {
				var ts time.Time
				switch res {
				case logger.Day:
					ts = time.Date(now.Year(), now.Month(), now.Day()-i, 23, 59, 59, 0, time.UTC)
				case logger.Month:
					ts = time.Date(now.Year(), now.Month()-time.Month(i), 1, 23, 59, 59, 0, time.UTC)
				case logger.Year:
					ts = time.Date(now.Year()-i, 1, 1, 23, 59, 59, 0, time.UTC)
				}
				v := float32(10000 + i)
				if s.Quantity == "egrid_feed" {
					v = -v
				}
				entries = append(entries, logger.Entry{Time: ts, Value: v})
			}
			if err := st.Upsert(ctx, s, entries); err != nil {
				t.Fatal(err)
			}
		}
	}

	macros := strings.NewReplacer(
		"$__timeFrom()", "'"+now.AddDate(0, 0, -90).Format(time.RFC3339)+"'",
		"$__timeTo()", "'"+now.Format(time.RFC3339)+"'")
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var d dashboard
		if err := json.Unmarshal(raw, &d); err != nil {
			t.Fatal(err)
		}
		queries := 0
		for _, p := range d.Panels {
			for _, q := range p.Targets {
				queries++
				rows, err := st.pool.Query(ctx, macros.Replace(q.RawSQL))
				if err != nil {
					t.Errorf("%s: %s: %v", file, p.Title, err)
					continue
				}
				n := 0
				for rows.Next() {
					n++
				}
				if err := rows.Err(); err != nil {
					t.Errorf("%s: %s: %v", file, p.Title, err)
				}
				rows.Close()
				if n == 0 {
					t.Errorf("%s: %s: no rows", file, p.Title)
				}
			}
		}
		if queries < 5 {
			t.Errorf("%s: only %d queries found", file, queries)
		}
	}
}
