#!/usr/bin/env bash
# Verify that the omnibus image's bundled PostgreSQL resolves legacy IANA
# timezone aliases (such as Asia/Calcutta) from /usr/share/zoneinfo.
set -euo pipefail

if (( EUID == 0 )); then
  tmp=$(mktemp -d)
  trap 'rm -rf "$tmp"' EXIT
  install -D -m 0755 "$0" "$tmp/postgres-tzdata.sh"
  chown -R postgres:postgres "$tmp"
  setpriv --reuid=postgres --regid=postgres --init-groups -- /bin/bash "$tmp/postgres-tzdata.sh"
  exit 0
fi

pg_major="${PG_MAJOR:-18}"
pg_bin="/usr/lib/postgresql/${pg_major}/bin"
test -x "${pg_bin}/initdb"
test -x "${pg_bin}/pg_ctl"
command -v psql >/dev/null

test -e /usr/share/zoneinfo/Asia/Calcutta
test -e /usr/share/zoneinfo/Asia/Kolkata

tmp=$(mktemp -d)
cleanup() {
  if [[ -f "$tmp/pgdata/postmaster.pid" ]]; then
    "${pg_bin}/pg_ctl" -D "$tmp/pgdata" -m immediate stop >/dev/null 2>&1 || true
  fi
  rm -rf "$tmp"
}
trap cleanup EXIT

"${pg_bin}/initdb" -D "$tmp/pgdata" --locale=en_US.UTF-8 >/dev/null 2>&1
"${pg_bin}/pg_ctl" -D "$tmp/pgdata" -l "$tmp/pg.log" -o "-k $tmp -c listen_addresses=" start >/dev/null

got_zones=$(psql -h "$tmp" -d postgres -v ON_ERROR_STOP=1 -tA -c "
  SELECT name || '|' || abbrev || '|' || utc_offset
  FROM pg_timezone_names
  WHERE name IN ('Asia/Calcutta', 'Asia/Kolkata')
  ORDER BY name;
")
want_zones=$'Asia/Calcutta|IST|05:30:00\nAsia/Kolkata|IST|05:30:00'
if [[ "$got_zones" != "$want_zones" ]]; then
  printf 'unexpected pg_timezone_names:\n%s\nwant:\n%s\n' "$got_zones" "$want_zones" >&2
  exit 1
fi

got_calcutta=$(psql -h "$tmp" -d postgres -v ON_ERROR_STOP=1 -tA -c "
  SELECT (timestamptz '2026-12-27 19:00:00+00' AT TIME ZONE 'Asia/Calcutta')::date
      || '|' || (EXTRACT(ISODOW FROM (timestamptz '2026-12-27 19:00:00+00' AT TIME ZONE 'Asia/Calcutta'))::int - 1)
      || '|' || EXTRACT(HOUR FROM (timestamptz '2026-12-27 19:00:00+00' AT TIME ZONE 'Asia/Calcutta'))::int;
")
got_kolkata=$(psql -h "$tmp" -d postgres -v ON_ERROR_STOP=1 -tA -c "
  SELECT (timestamptz '2026-12-27 19:00:00+00' AT TIME ZONE 'Asia/Kolkata')::date
      || '|' || (EXTRACT(ISODOW FROM (timestamptz '2026-12-27 19:00:00+00' AT TIME ZONE 'Asia/Kolkata'))::int - 1)
      || '|' || EXTRACT(HOUR FROM (timestamptz '2026-12-27 19:00:00+00' AT TIME ZONE 'Asia/Kolkata'))::int;
")
if [[ "$got_calcutta" != "2026-12-28|0|0" || "$got_kolkata" != "2026-12-28|0|0" ]]; then
  printf 'unexpected AT TIME ZONE result: calcutta=%s kolkata=%s\n' "$got_calcutta" "$got_kolkata" >&2
  exit 1
fi
