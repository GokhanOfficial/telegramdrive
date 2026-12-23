#!/usr/bin/env bash
# Smoke test of a built TelegramDrive image before it is published: the binary
# starts, and under the restrictions of deploy/docker-compose.yml the app's own
# backup job dumps a real PostgreSQL (the compose file's image) with the shipped
# pg_dump, and that server's pg_restore loads the archive.
#
#   scripts/smoke-image.sh IMAGE
#
# The image must already be in the local Docker engine. Everything the script
# creates carries its own name and is removed again.
set -euo pipefail

image=${1:?usage: smoke-image.sh IMAGE}
cd "$(dirname "$0")/.."
postgres=$(grep -oE 'postgres:[0-9]+-alpine' deploy/docker-compose.yml | head -1)
name=tgd-smoke-$$
app=$name-app pg=$name-pg
work=$(mktemp -d)

cleanup() {
  docker rm -fv "$app" "$pg" >/dev/null 2>&1 || true
  docker volume rm "$name" >/dev/null 2>&1 || true
  docker network rm "$name" >/dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT

fail() {
  echo "FAIL: $*" >&2
  docker logs --tail 40 "$app" >&2 || true
  exit 1
}

# The limits of the telegramdrive service in deploy/docker-compose.yml.
hardened=(--user 65532:65532 --read-only --tmpfs /tmp:size=64m,mode=1777
  --cap-drop ALL --security-opt no-new-privileges:true --memory 1536m)

echo "- the binary and pg_dump start"
docker run --rm "${hardened[@]}" "$image" version
docker run --rm "${hardened[@]}" --entrypoint /usr/bin/pg_dump "$image" --version

echo "- $postgres"
docker network create "$name" >/dev/null
docker run -d --name "$pg" --network "$name" -e POSTGRES_PASSWORD=smoke-test-only "$postgres" >/dev/null
# TCP is only served by the final server, not by the one that runs initdb.
for _ in $(seq 60); do
  docker exec "$pg" pg_isready -q -h 127.0.0.1 -U postgres && break
  sleep 1
done
docker exec "$pg" pg_isready -q -h 127.0.0.1 -U postgres || fail "PostgreSQL did not start"

echo "- the app writes a backup"
# A named volume takes over the image's /data ownership, like a chowned ./data.
docker run -d --name "$app" --network "$name" "${hardened[@]}" -v "$name:/data" \
  -e TELEGRAMDRIVE_TELEGRAM_BACKEND=fake \
  -e TELEGRAMDRIVE_DATABASE_DRIVER=postgres \
  -e "TELEGRAMDRIVE_DATABASE_DSN=postgres://postgres:smoke-test-only@$pg:5432/postgres?sslmode=disable" \
  -e KRATOS_PUBLIC_URL=/_auth -e KRATOS_INTERNAL_URL=http://kratos.invalid:4433 \
  "$image" >/dev/null
dump=
for _ in $(seq 60); do
  [ "$(docker inspect -f '{{.State.Running}}' "$app")" = true ] || fail "the app exited"
  rm -rf "$work/backups"
  if docker cp "$app:/data/backups" "$work/backups" >/dev/null 2>&1; then
    dump=$(find "$work/backups" -name 'telegramdrive-*.dump' | head -1)
    [ -z "$dump" ] || break
  fi
  sleep 1
done
[ -n "$dump" ] || fail "no backup after 60 s"
docker exec "$app" /telegramdrive healthcheck || fail "healthcheck"

echo "- the server's pg_restore loads it"
docker cp "$dump" "$pg:/tmp/backup.dump" >/dev/null
docker exec "$pg" createdb -U postgres restored
docker exec "$pg" pg_restore -U postgres --exit-on-error -d restored /tmp/backup.dump || fail "restore"
users=$(docker exec "$pg" psql -U postgres -d restored -Atc "SELECT to_regclass('public.users')")
[ "$users" = users ] || fail "the restored database has no users table"

echo "- CA certificates and time zones"
docker cp -L "$app:/etc/ssl/certs/ca-certificates.crt" "$work/ca.crt" >/dev/null || fail "no CA bundle"
docker cp -L "$app:/usr/share/zoneinfo/Europe/Istanbul" "$work/zone" >/dev/null || fail "no tzdata"
[ -s "$work/ca.crt" ] && [ -s "$work/zone" ] || fail "empty CA bundle or tzdata"
echo "image smoke test: ok"
