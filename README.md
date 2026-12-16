# home-energy

Collects home energy data into PostgreSQL for long-term storage and Grafana dashboards. So far
it has one source, the RCT Power inverter (`home-energy inverter ...`); more are planned (EVCC
charging sessions, heat pump, battery counters, manual meter readings).

`home-energy inverter sync` copies the history (`logger.*` series) of an RCT Power inverter into
PostgreSQL. It connects out to the inverter on TCP 8899, runs once and exits, so it
is meant to be started once a day. It collects no live power values.

Stored series (resolution/quantity): `day`, `month` and `year` for `eload`, `egrid_load`,
`egrid_feed`, `eac`, `ea`, `eb` (Wh); `minutes` (average W per 5 minutes) for the same plus `soc`
(0..1) and `ebat`. Everything is in one table, `history`, and the views `energy_daily`,
`energy_monthly`, `energy_yearly` and `power_5min` are the intended dashboard sources.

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
      POSTGRES_DB: rct
      POSTGRES_USER: rct
      POSTGRES_PASSWORD: ${RCT_PG_PASSWORD}
    volumes:
      - rct-pgdata:/var/lib/postgresql   # postgres 18+ keeps its versioned data dir below this path
    # ports: ["127.0.0.1:5433:5432"]       # only if Grafana runs outside this compose network
    healthcheck:
      test: ["CMD-SHELL", "pg_isready -U rct -d rct"]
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
      RCT_DSN: postgres://rct:${RCT_PG_PASSWORD}@rct-postgres:5432/rct?sslmode=disable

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

They need a PostgreSQL datasource pointing at the `rct` database (host `postgres`, port 5432 if
Grafana is on the same Compose network). Import each under Dashboards > New > Import and pick
that datasource when asked. The queries use only the views `energy_daily`, `energy_monthly` and
`energy_yearly` and the table `history`; `go test ./internal/store` runs every query against a
real PostgreSQL.

### Read-only user for Grafana

Create it once, as the Postgres superuser or the `rct` owner (the tables and views exist after
the first sync). Use a URL-safe password if you also put it in a DSN.

```sh
docker compose exec postgres psql -U rct -d rct <<'SQL'
CREATE ROLE grafana LOGIN PASSWORD 'change-me';
GRANT CONNECT ON DATABASE rct TO grafana;
GRANT USAGE ON SCHEMA public TO grafana;
GRANT SELECT ON ALL TABLES IN SCHEMA public TO grafana;  -- history and the views
ALTER DEFAULT PRIVILEGES FOR ROLE rct IN SCHEMA public GRANT SELECT ON TABLES TO grafana;
SQL
```

The default-privileges line covers views the collector adds in later versions. Use the user
`grafana` in the Grafana datasource, with TLS mode `disable` on the internal Compose network.

## Backup

```sh
docker compose exec -T rct-postgres pg_dump -U rct -Fc rct > rct-$(date +%F).dump
```

## Development

`go test ./...` (the store tests start an embedded PostgreSQL, downloaded on first use; skipped
with `-short`, or set `RCT_TEST_DATABASE_URL` to use your own).
