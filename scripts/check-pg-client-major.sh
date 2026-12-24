#!/usr/bin/env bash
# check-pg-client-major.sh DSN — fail unless the pg_dump, pg_restore and psql the backup
# tests will run have the major version of the server (CAMBR-DF280).
#
# A newer pg_dump writes settings an older server refuses on restore (a version 18
# dump holds `SET transaction_timeout`, unknown to 16), and an older pg_dump refuses
# a newer server. The backup tests then fail on the restore, far from the cause. This
# check fails the step first, naming both versions.
#
# With PG_TEST_CONTAINER set (a container name or ID), the backup tests run the tools
# inside that container (internal/backup/pg.go), so this checks those tools, and asks
# the server the DSN names for its version with the container's own psql. Nothing
# then comes from the runner image: CI passes the service container's ID, so the step
# works whatever Ubuntu ubuntu-latest is (CAMBR-DF293). The DSN must be reachable from
# inside the container: in CI, localhost:5432 there is the service's own server; a DSN
# it cannot reach fails the check. Without PG_TEST_CONTAINER, the tools on PATH are
# checked against the server the DSN names.
set -euo pipefail

dsn="${1:?usage: check-pg-client-major.sh DSN}"
container="${PG_TEST_CONTAINER:-}"

major() { # first number of "<tool> (PostgreSQL) 16.11 (...)"
  awk '{print $3}' | cut -d. -f1
}

if [ -n "$container" ]; then
  where="in container $container"
  # The DSN travels in the environment, not on docker's command line.
  server_num="$(PG_CHECK_DSN="$dsn" docker exec -e PG_CHECK_DSN "$container" sh -c 'psql "$PG_CHECK_DSN" -tAc "SHOW server_version_num"')"
else
  where="on PATH"
  server_num="$(psql "$dsn" -tAc 'SHOW server_version_num')"
fi
server="$((server_num / 10000))"
status=0
for tool in pg_dump pg_restore psql; do
  if [ -n "$container" ]; then
    version="$(docker exec "$container" "$tool" --version)" || { echo "::error::$tool is not in container $container"; status=1; continue; }
  else
    command -v "$tool" >/dev/null || { echo "::error::$tool is not on PATH"; status=1; continue; }
    version="$("$tool" --version)"
  fi
  client="$(printf '%s\n' "$version" | major)"
  echo "$tool $client ($where), server $server"
  if [ "$client" != "$server" ]; then
    echo "::error::$tool is version $client but the server is version $server: run the backup tests with PG_TEST_CONTAINER set to the database container, or install postgresql-client-$server and put its bin directory first on PATH"
    status=1
  fi
done
exit "$status"
