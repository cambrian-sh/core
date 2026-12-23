#!/usr/bin/env bash
# check-pg-client-major.sh DSN — fail unless pg_dump, pg_restore and psql on PATH have
# the major version of the server DSN names (CAMBR-DF280).
#
# A newer pg_dump writes settings an older server refuses on restore (a version 18
# dump holds `SET transaction_timeout`, unknown to 16), and an older pg_dump refuses
# a newer server. The backup tests then fail on the restore, far from the cause. This
# check fails the step first, naming both versions.
set -euo pipefail

dsn="${1:?usage: check-pg-client-major.sh DSN}"

major() { # first number of "<tool> (PostgreSQL) 16.11 (...)"
  "$1" --version | awk '{print $3}' | cut -d. -f1
}

server_num="$(psql "$dsn" -tAc 'SHOW server_version_num')"
server="$((server_num / 10000))"
status=0
for tool in pg_dump pg_restore psql; do
  path="$(command -v "$tool")" || { echo "::error::$tool is not on PATH"; status=1; continue; }
  client="$(major "$tool")"
  echo "$tool $client ($path), server $server"
  if [ "$client" != "$server" ]; then
    echo "::error::$tool is version $client but the server is version $server: install postgresql-client-$server and put its bin directory first on PATH"
    status=1
  fi
done
exit "$status"
