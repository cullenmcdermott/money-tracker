#!/bin/sh
# Run the tests against TEST_DATABASE_URL if set, else against a throwaway
# Postgres in data/pg-test (port 5434), stopped afterwards. Usage: sh scripts/test.sh [go test args]
set -eu

# main.go embeds web/dist; keep the build happy even without `just setup`.
[ -f web/dist/.keep ] || { mkdir -p web/dist; touch web/dist/.keep; }

if [ -z "${TEST_DATABASE_URL:-}" ]; then
  for tool in initdb pg_ctl psql createdb; do
    command -v "$tool" >/dev/null 2>&1 || {
      echo "scripts/test.sh: $tool not found in PATH; install postgresql_17 or set TEST_DATABASE_URL" >&2
      exit 1
    }
  done
  [ -f data/pg-test/PG_VERSION ] || initdb -D data/pg-test -U postgres --auth=trust -E UTF8 >/dev/null
  if ! pg_ctl -D data/pg-test status >/dev/null 2>&1; then
    pg_ctl -D data/pg-test -l data/pg-test.log -w -o "-p 5434 -c listen_addresses=127.0.0.1 -c unix_socket_directories= -c fsync=off" start >/dev/null
    trap 'pg_ctl -D data/pg-test stop >/dev/null' EXIT
  fi
  psql -h 127.0.0.1 -p 5434 -U postgres -tAc "SELECT 1 FROM pg_database WHERE datname='money_test'" | grep -q 1 || createdb -h 127.0.0.1 -p 5434 -U postgres money_test
  TEST_DATABASE_URL="postgres://postgres@127.0.0.1:5434/money_test?sslmode=disable"
  export TEST_DATABASE_URL
fi

go vet ./...
[ "$#" -gt 0 ] || set -- ./...
go test "$@"