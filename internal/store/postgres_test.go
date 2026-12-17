package store

import (
	"context"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	embedded "github.com/fergusstrange/embedded-postgres"
	"github.com/jackc/pgx/v5/pgxpool"

	"home-energy/internal/logger"
)

// testDSN returns a database to test against: RCT_TEST_DATABASE_URL if set, otherwise a
// throwaway PostgreSQL started from downloaded binaries (cached after the first run).
func testDSN(t *testing.T) string {
	t.Helper()
	if dsn := os.Getenv("RCT_TEST_DATABASE_URL"); dsn != "" {
		return dsn
	}
	if testing.Short() {
		t.Skip("short mode: skipping embedded PostgreSQL")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := uint32(ln.Addr().(*net.TCPAddr).Port)
	ln.Close()

	dir := t.TempDir()
	pg := embedded.NewDatabase(embedded.DefaultConfig().
		Port(port).
		DataPath(dir + "/data").
		RuntimePath(dir + "/run").
		BinariesPath(os.TempDir() + "/rct-collector-embedded-pg"))
	if err := pg.Start(); err != nil {
		t.Fatalf("start embedded postgres: %v", err)
	}
	t.Cleanup(func() { pg.Stop() })
	return "postgres://postgres:postgres@127.0.0.1:" + strconv.Itoa(int(port)) + "/postgres?sslmode=disable"
}

func series(res logger.Resolution, q string) logger.Series {
	for _, s := range logger.ByResolution(res) {
		if s.Quantity == q {
			return s
		}
	}
	panic(q)
}

func TestPostgres(t *testing.T) {
	ctx := context.Background()
	dsn := testDSN(t)
	st, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st2, err := Open(ctx, dsn) // schema is idempotent
	if err != nil {
		t.Fatal(err)
	}
	st2.Close()

	day := time.Date(2026, 12, 12, 23, 59, 59, 0, time.UTC)
	load, feed := series(logger.Day, "eload"), series(logger.Day, "egrid_feed")

	if _, ok, err := st.Latest(ctx, load); err != nil || ok {
		t.Fatalf("Latest on empty series: ok=%v err=%v", ok, err)
	}
	if err := st.Upsert(ctx, load, []logger.Entry{{Time: day.AddDate(0, 0, -1), Value: 24817.705}, {Time: day, Value: 24613.271}}); err != nil {
		t.Fatal(err)
	}
	if err := st.Upsert(ctx, feed, []logger.Entry{{Time: day, Value: -5.5947213}}); err != nil {
		t.Fatal(err)
	}
	// overwrite, not duplicate
	if err := st.Upsert(ctx, load, []logger.Entry{{Time: day, Value: 24700.5}}); err != nil {
		t.Fatal(err)
	}

	got, ok, err := st.Latest(ctx, load)
	if err != nil || !ok || !got.Equal(day) {
		t.Fatalf("Latest = %v %v %v", got, ok, err)
	}

	var n int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM solar.history WHERE resolution='day' AND quantity='eload'`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("rows = %d err=%v", n, err)
	}
	var date time.Time
	var loadWh, feedWh float64
	err = st.pool.QueryRow(ctx, `SELECT day, load_wh, grid_feed_wh FROM solar.energy_daily WHERE day = '2026-12-12'`).Scan(&date, &loadWh, &feedWh)
	if err != nil {
		t.Fatal(err)
	}
	if loadWh != 24700.5 || feedWh != 5.5947213 {
		t.Fatalf("view row: load=%v feed=%v", loadWh, feedWh)
	}
}

func TestFloat32ToFloat64(t *testing.T) {
	if got := float32ToFloat64(24613.271); got != 24613.271 {
		t.Fatalf("got %v", got)
	}
}

// A database from before migrations has history and the views in public; they must move to solar
// with their data.
func TestMigrateLegacyPublicLayout(t *testing.T) {
	ctx := context.Background()
	dsn := testDSN(t)
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err := admin.Exec(ctx, `CREATE DATABASE legacy`); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Database = "legacy"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	_, err = pool.Exec(ctx, `
		CREATE TABLE history (resolution text NOT NULL, quantity text NOT NULL, ts timestamptz NOT NULL,
			value double precision NOT NULL, PRIMARY KEY (resolution, quantity, ts));
		INSERT INTO history VALUES ('day', 'eload', '2026-12-12 23:59:59+00', 100);
		CREATE VIEW energy_daily AS SELECT (ts AT TIME ZONE 'UTC')::date AS day, max(value) FILTER (WHERE quantity = 'eload') AS load_wh, NULL::float8 AS grid_load_wh, NULL::float8 AS grid_feed_wh, NULL::float8 AS inverter_ac_wh, NULL::float8 AS pv_a_wh, NULL::float8 AS pv_b_wh FROM history GROUP BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 { // second run must be a no-op
		if err := Migrate(ctx, pool); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM solar.history`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("solar.history rows = %d, err %v", n, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM solar.energy_monthly`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	var left *string
	if err := pool.QueryRow(ctx, `SELECT to_regclass('public.history')::text`).Scan(&left); err != nil || left != nil {
		t.Fatalf("public.history still exists: %v %v", left, err)
	}
}
