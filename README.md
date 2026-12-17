# home-energy

Collects home energy data into PostgreSQL for long-term storage and Grafana dashboards. So far
it has one source, the RCT Power inverter (`home-energy inverter ...`); more are planned (EVCC
charging sessions, heat pump, battery counters, manual meter readings).

`home-energy inverter sync` copies the history (`logger.*` series) of an RCT Power inverter into
PostgreSQL. It connects out to the inverter on TCP 8899, runs once and exits, so it
is meant to be started once a day. It collects no live power values.

Stored series (resolution/quantity): `day`, `month` and `year` for `eload`, `egrid_load`,
`egrid_feed`, `eac`, `ea`, `eb` (Wh); `minutes` (average W per 5 minutes) for the same plus `soc`
(0..1) and `ebat`. Everything is in one table, `solar.history`, and the views `solar.energy_daily`,
`solar.energy_monthly`, `solar.energy_yearly` and `solar.power_5min` are the intended dashboard
sources.

## Database layout

One PostgreSQL database, `energy`, with a schema per data owner: `solar` (inverter history),
and the so far empty `meter`, `tariff` and `vehicle` (manual meter readings, prices, EVCC
charging sessions). The schema is versioned: every command applies the pending
`internal/store/migrations/NNN_*.sql` on start (recorded in `public.schema_migration`), so there
is nothing to set up by hand. Prices will be in EUR.

Notes:
- Days are **UTC days**, as in the inverter's own day series. This is 01:00–01:00 local time in
  winter and 02:00–02:00 in summer.
- The inverter's minutes series reaches back about 60–90 days; the day series back to the
  installation. The first run imports everything and takes about 15 minutes; later runs take
  about a minute. The inverter drops roughly one request in five; the client retries.
- Run only one client against the inverter at a time (do not run two syncs concurrently).

## Configuration

| Setting | Flag | Environment | Default |
|---|---|---|---|
| Inverter address | `-addr` | `RCT_ADDR` | `192.168.1.100:8899` |
| PostgreSQL DSN | `-dsn` | `RCT_DSN` | required |
| Minutes backfill limit | `-minutes-horizon` | | `1440h` (60 days) |

`home-energy inverter probe` fetches series read-only and prints a summary (for diagnostics).

## Docker Compose

Add to your compose file (set `RCT_PG_PASSWORD` in an `.env` file next to it). The password goes unescaped into the DSN
URL, so use only URL-safe characters, e.g. `openssl rand -hex 24`. Postgres only reads its user,
database and password variables when the data volume is first created; to change them later,
alter the role in Postgres or recreate the volume.

```yaml
services:
  rct-postgres:
    image: postgres:19
    restart: unless-stopped
    environment:
      POSTGRES_DB: energy
      POSTGRES_USER: energy
      POSTGRES_PASSWORD: ${RCT_PG_PASSWORD}
    volumes:
      - rct-pgdata:/var/lib/postgresql   # postgres 18+ keeps its versioned data dir below this path
    # ports: ["127.0.0.1:5433:5432"]       # only if Grafana runs outside this compose network
    healthcheck:
      test: ["CMD-SHELL", "pg_isready -U energy -d energy"]
      interval: 10s
      retries: 5

  home-energy:
    build: /path/to/home-energy            # or an image you have built and tagged
    profiles: ["manual"]                   # not started by `docker compose up`
    restart: "no"
    depends_on:
      rct-postgres:
        condition: service_healthy
    environment:
      RCT_ADDR: 192.168.1.100:8899
      RCT_DSN: postgres://energy:${RCT_PG_PASSWORD}@rct-postgres:5432/energy?sslmode=disable

volumes:
  rct-pgdata:
```

Run once by hand: `docker compose run --rm home-energy` (the image's default command is
`inverter sync`).

## Daily run with a systemd timer

`/etc/systemd/system/home-energy-inverter.service`:

```ini
[Unit]
Description=Copy RCT inverter history to PostgreSQL
After=docker.service network-online.target
Wants=network-online.target

[Service]
Type=oneshot
WorkingDirectory=/path/to/compose-dir
ExecStart=/usr/bin/docker compose run --rm -T home-energy
TimeoutStartSec=1h
```

`/etc/systemd/system/home-energy-inverter.timer`:

```ini
[Unit]
Description=Daily RCT history sync

[Timer]
OnCalendar=*-*-* 03:30:00
RandomizedDelaySec=10min
Persistent=true

[Install]
WantedBy=timers.target
```

- `-T` is needed because systemd provides no TTY.
- Find the docker path with `which docker`. With Docker installed as a **snap** it is
  `/snap/bin/docker`, and the unit should say `After=snap.docker.dockerd.service` instead of
  `docker.service`. The snap can only read compose files below your home directory.
- A request is retried up to 10 times, so the sync normally exits 0. It exits 1 if a series
  still fails; the next run resumes from the last stored entry.

Enable with `systemctl daemon-reload && systemctl enable --now home-energy-inverter.timer`; check with
`systemctl list-timers home-energy-inverter.timer` and `journalctl -u home-energy-inverter`. A failed run is
harmless: the next run resumes from the last stored entry per series.

## Grafana dashboards

Two dashboards for Grafana 13 (written for v13.4) are in `grafana/`:

- `solar-energy.json`, **Solar energy**: the recent view, 7 days by default. It has summary
  figures (consumption, PV production, import, feed-in, self-sufficiency, self-consumption),
  daily energy, daily PV string yield and collector health. All panels follow the time range.
- `solar-energy-history.json`, **Solar energy history**: everything since installation, with
  monthly and yearly charts, a year-over-year comparison and monthly PV string yield. It
  ignores the time range.

They need a PostgreSQL datasource pointing at the `energy` database (host `postgres`, port 5432 if
Grafana is on the same Compose network). Import each under Dashboards > New > Import and pick
that datasource when asked. The queries use only the views `solar.energy_daily`, `solar.energy_monthly` and
`solar.energy_yearly` and the table `solar.history`; `go test ./internal/store` runs every query against a
real PostgreSQL.

### Read-only user for Grafana

Create it once, as the Postgres superuser or the `energy` owner (the tables and views exist after
the first sync). Use a URL-safe password if you also put it in a DSN.

```sh
docker compose exec postgres psql -U energy -d energy <<'SQL'
CREATE ROLE grafana LOGIN PASSWORD 'change-me';
GRANT CONNECT ON DATABASE energy TO grafana;
GRANT USAGE ON SCHEMA solar, meter, tariff, vehicle TO grafana;
GRANT SELECT ON ALL TABLES IN SCHEMA solar, meter, tariff, vehicle TO grafana;
ALTER DEFAULT PRIVILEGES FOR ROLE energy IN SCHEMA solar, meter, tariff, vehicle
    GRANT SELECT ON TABLES TO grafana;
SQL
```

The default-privileges statement covers tables and views added by later migrations. If the
database owner is not called `energy` (see the next section), use its name in `FOR ROLE`. Use the user
`grafana` in the Grafana datasource, with TLS mode `disable` on the internal Compose network.

## Upgrading an install from before the rename (database `rct`)

The first run of the new version moves `history` and the views from `public` to `solar` by
itself. The database rename and the Grafana changes are manual:

1. Stop the timer (`systemctl stop home-energy-inverter.timer`, or the old `rct-collector.timer`)
   and make a backup (see below).
2. Rename the database. It cannot be renamed while connected to it, and Grafana's connection
   must be closed, so connect to `postgres` and stop Grafana first:
   `docker compose stop grafana`, then
   `docker compose exec postgres psql -U rct -d postgres -c "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname='rct' AND pid <> pg_backend_pid()" -c "ALTER DATABASE rct RENAME TO energy"`.
   The owner role can stay `rct`; then keep `rct` in the DSN and in the `FOR ROLE` above.
3. Change the database name to `energy` in the DSN of the compose service, in
   `POSTGRES_DB`/healthcheck if you want them consistent, and in the Grafana datasource.
4. Rebuild the image and run once by hand: `docker compose run --rm home-energy`. The migration
   output is silent; check with `\dt solar.*`.
5. Give the `grafana` role access to the new schemas (the `GRANT USAGE` and `ALTER DEFAULT
   PRIVILEGES` statements above; the existing `public` grants no longer matter), restart
   Grafana, and re-import both dashboards (the queries now say `solar.`).
6. Re-enable the timer.

## Backup

```sh
docker compose exec -T rct-postgres pg_dump -U energy -Fc energy > energy-$(date +%F).dump
```

## Development

`go test ./...` (the store tests start an embedded PostgreSQL, downloaded on first use; skipped
with `-short`, or set `RCT_TEST_DATABASE_URL` to use your own).
