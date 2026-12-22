#!/usr/bin/env bash
# Runs a TelegramDrive binary with the bundled Ory Kratos exactly as
# deploy/docker-compose.yml defines them and walks through the account life
# cycle: first administrator, sign-in, invitation, fresh sign-in, logout.
#
#   scripts/test-kratos.sh path/to/linux/telegramdrive
#
# It uses a compose project, volume and port of its own and the fake Telegram
# backend, so a running installation is not touched.
set -euo pipefail

binary=$(realpath "${1:?usage: test-kratos.sh path/to/telegramdrive}")
cd "$(dirname "$0")/../deploy"
work=$(mktemp -d)
export TD_HTTP_PORT=${TEST_PORT:-18099}
base=http://localhost:$TD_HTTP_PORT
image=telegramdrive-kratos-test

cat > "$work/override.yml" <<EOF
services:
  telegramdrive:
    image: $image
    pull_policy: never
    env_file: !reset []
    environment:
      TELEGRAMDRIVE_TELEGRAM_BACKEND: fake
    volumes: !reset []
    tmpfs:
      - /data:size=64m,uid=65532,gid=65532,mode=0700
EOF
compose() { docker compose -p telegramdrive-kratos-test --env-file /dev/null -f docker-compose.yml -f "$work/override.yml" "$@"; }
account() { compose exec -T kratos sh /etc/kratos/user.sh "$@"; }
cleanup() {
  compose down --volumes >/dev/null 2>&1 || true
  docker image rm "$image" >/dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT

fail() {
  echo "FAIL: $*" >&2
  compose logs --tail 30 >&2
  exit 1
}

# call JAR METHOD PATH [JSON]: prints the status; the body lands in $work/body.
call() {
  local args=(-sS -o "$work/body" -w '%{http_code}' -b "$work/$1" -c "$work/$1" -X "$2"
    -H 'Accept: application/json' -H 'X-TGD-CSRF: 1' -H "Origin: $base")
  [ $# -lt 4 ] || args+=(-H 'Content-Type: application/json' --data "$4")
  curl "${args[@]}" "$base$3"
}

expect() {
  local want=$1 got
  shift
  got=$(call "$@")
  [ "$got" = "$want" ] || fail "$2 $3 returned $got, want $want: $(head -c 400 "$work/body")"
}

# login JAR IDENTIFIER PASSWORD [QUERY]: what the web UI does.
login() {
  expect 200 "$1" GET "/_auth/self-service/login/browser${4-}"
  local flow csrf
  flow=$(jq -r .id "$work/body")
  csrf=$(jq -r '.ui.nodes[] | select(.attributes.name == "csrf_token").attributes.value' "$work/body")
  call "$1" POST "/_auth/self-service/login?flow=$flow" \
    "$(jq -nc --arg i "$2" --arg p "$3" --arg c "$csrf" '{method:"password",identifier:$i,password:$p,csrf_token:$c}')"
}

random() { od -An -tx1 -N12 /dev/urandom | tr -d ' \n'; }
twice() { printf '%s\n%s\n' "$1" "$1"; }
first=$(random) second=$(random) third=$(random)

# webdav USER PASSWORD: prints the status of a listing.
webdav() { curl -s -o /dev/null -w '%{http_code}' -u "$1:$2" -X PROPFIND -H 'Depth: 0' "$base/webdav/"; }

cp "$binary" "$work/telegramdrive"
chmod 755 "$work/telegramdrive"
printf 'FROM gcr.io/distroless/static-debian12:nonroot\nCOPY telegramdrive /telegramdrive\nENV TELEGRAMDRIVE_HTTP_ADDRESS=0.0.0.0:8080 TELEGRAMDRIVE_DATA_DIR=/data\nENTRYPOINT ["/telegramdrive"]\nCMD ["serve"]\n' > "$work/Dockerfile"
docker build -q -t "$image" "$work" >/dev/null
compose up -d --wait 2>"$work/up" || { cat "$work/up" >&2; fail "the services did not start"; }

echo "- the admin API and registration stay closed"
[ -z "$(docker port "$(compose ps -q kratos)")" ] || fail "a Kratos port is published"
kratos_ip=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$(compose ps -q kratos)")
listening=$(compose exec -T kratos netstat -ltn)
grep -q '127.0.0.1:4434 ' <<<"$listening" || fail "the admin API is not bound to loopback ($kratos_ip): $listening"
expect 404 anon GET /_auth/admin/identities
expect 404 anon GET /_auth/self-service/registration/browser
expect 401 anon GET /api/auth/me

echo "- first administrator"
twice "$first" | account admin owner@example.com owner >/dev/null 2>&1 || fail "user.sh admin"
if twice "$first" | account user owner@example.com owner >/dev/null 2>&1; then fail "a duplicate was created"; fi
[ "$(login owner owner "not-$first")" = 400 ] || fail "a wrong password was accepted"
[ "$(login owner OWNER@example.com "$first")" = 200 ] || fail "sign in: $(cat "$work/body")"
expect 200 owner GET /api/auth/me
[ "$(jq -r '.user.username + "/" + .user.role' "$work/body")" = owner/admin ] || fail "not an administrator: $(cat "$work/body")"

echo "- invitation"
expect 201 owner POST /api/admin/invites '{"expires_in_hours":1}'
invite=$(jq -r .url "$work/body")
new=$(jq -nc --arg p "$second" '{email:"guest@example.com",username:"guest",password:$p}')
expect 201 anon POST "/api/invites/${invite#/invite/}/accept" "$new"
expect 404 anon POST "/api/invites/${invite#/invite/}/accept" "$new"
[ "$(login guest guest "$second")" = 200 ] || fail "guest sign in: $(cat "$work/body")"
expect 200 guest GET /api/auth/me
[ "$(jq -r .user.role "$work/body")" = user ] || fail "the guest is not a plain user"
expect 403 guest GET /api/admin/users

echo "- a fresh sign-in, and WebDAV on its own password"
before=$(call owner GET /_auth/sessions/whoami >/dev/null; jq -r .authenticated_at "$work/body")
[ "$(login owner owner "$first" '?refresh=true')" = 200 ] || fail "refresh: $(cat "$work/body")"
call owner GET /_auth/sessions/whoami >/dev/null
[ "$(jq -r .authenticated_at "$work/body")" != "$before" ] || fail "refresh did not renew the sign-in time"
expect 201 owner POST /api/auth/app-passwords '{"label":"test"}'
[ "$(webdav owner "$(jq -r .password "$work/body")")" = 207 ] || fail "WebDAV refused an application password"
[ "$(webdav owner "$first")" = 401 ] || fail "WebDAV accepted the account password"

echo "- logout"
cp "$work/owner" "$work/stolen"
expect 200 owner GET /_auth/self-service/logout/browser
token=$(jq -r .logout_token "$work/body")
expect 204 owner POST /api/auth/logout
expect 204 owner GET "/_auth/self-service/logout?token=$token"
expect 401 stolen GET /api/auth/me

echo "- new password from the server"
twice "$third" | account password guest@example.com >/dev/null 2>&1 || fail "user.sh password"
[ "$(login guest2 guest "$second")" = 400 ] || fail "the old password still works"
[ "$(login guest2 guest "$third")" = 200 ] || fail "the new password does not work"
account reset-2fa guest >/dev/null 2>&1 || fail "user.sh reset-2fa"

echo "- accounts survive a restart"
compose restart kratos >/dev/null 2>&1
compose up -d --wait >/dev/null 2>&1 || fail "Kratos did not come back"
expect 200 guest2 GET /_auth/sessions/whoami
echo "bundled Kratos: ok"
