#!/bin/sh
set -e

# Durability is off because the data does not outlive the container.
docker-entrypoint.sh postgres \
  -c listen_addresses=127.0.0.1 -c max_connections=20 -c shared_buffers=32MB \
  -c fsync=off -c synchronous_commit=off -c full_page_writes=off &

# Over TCP, because the image's setup phase answers on the Unix socket only.
tries=0
until pg_isready -q -h 127.0.0.1; do
  tries=$((tries + 1))
  if [ "$tries" -ge 60 ]; then
    echo "PostgreSQL did not start" >&2
    exit 1
  fi
  sleep 1
done

exec demo
