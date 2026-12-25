#!/bin/sh
# Demo only: Postgres and the API in one container. Storage is temporary, so
# every fresh container starts empty and loads the synthetic exports again.
set -eu
PGDATA="${PGDATA:-/var/lib/postgresql/data}"
if [ "$(id -u)" = 0 ]; then
  mkdir -p "$PGDATA"
  chown -R postgres "$PGDATA"
  exec gosu postgres "$0"
fi
[ -s "$PGDATA/PG_VERSION" ] || initdb -D "$PGDATA" --auth=trust --encoding=UTF8 >/dev/null
rm -f "$PGDATA/postmaster.pid"
pg_ctl -D "$PGDATA" -w -o "-c listen_addresses=127.0.0.1 -c port=5432 -c unix_socket_directories=/tmp -c shared_buffers=32MB -c max_connections=20 -c log_min_error_statement=panic -c log_error_verbosity=terse" start >/dev/null
if ! psql -h 127.0.0.1 -U postgres -tAc "SELECT 1 FROM pg_roles WHERE rolname='app'" | grep -q 1; then
  psql -h 127.0.0.1 -U postgres -q -c "CREATE ROLE app LOGIN" -c "CREATE DATABASE golden OWNER app"
fi
export DATABASE_URL="postgres://app@127.0.0.1:5432/golden?sslmode=disable&pool_max_conns=8"
exec "${SERVER_BIN:-/app/server}"
