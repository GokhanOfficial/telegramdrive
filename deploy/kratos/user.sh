#!/bin/sh
# Manages the accounts of the bundled Kratos. It talks to the admin API, which
# only listens inside the container, so run it there:
#
#   docker compose exec kratos sh /etc/kratos/user.sh admin <email> <username>
#   docker compose exec kratos sh /etc/kratos/user.sh user <email> <username>
#   docker compose exec kratos sh /etc/kratos/user.sh password <username>
#   docker compose exec kratos sh /etc/kratos/user.sh reset-2fa <username>
set -eu
umask 077
export KRATOS_ADMIN_URL=http://127.0.0.1:4434 SQA_OPT_OUT=true

usage() {
  echo "usage: user.sh admin <email> <username> | user <email> <username> | password <username or email> | reset-2fa <username or email>" >&2
  exit 2
}

fail() {
  echo "user.sh: $*" >&2
  exit 1
}

# api METHOD PATH [BODY]: prints the response body and fails on an HTTP error.
# The body goes over a pipe, so a password never shows up in the process list.
api() {
  length=$(printf %s "${3-}" | wc -c)
  # nc hangs up as soon as its input ends, which cancels a request still being
  # worked on, so keep the input open until the answer starts.
  answer=$(mktemp)
  {
    printf '%s %s HTTP/1.0\r\nHost: 127.0.0.1\r\nAccept: application/json\r\nContent-Type: application/json\r\nContent-Length: %s\r\n\r\n%s' \
      "$1" "$2" "$length" "${3-}"
    until [ -s "$answer" ]; do sleep 0.1; done
  } | {
    nc -w 60 127.0.0.1 4434 >> "$answer" || true
    echo >> "$answer" # ends the wait if there was no answer
  }
  reply=$(tr -d '\r' < "$answer")
  rm -f "$answer"
  status=$(printf '%s\n' "$reply" | sed -n '1s/^HTTP[^ ]* \([0-9]*\).*/\1/p')
  body=$(printf '%s\n' "$reply" | sed '1,/^$/d')
  case $status in
    2??) printf '%s\n' "$body" ;;
    "") fail "Kratos did not answer; is it running?" ;;
    409) fail "an account with this email or username already exists" ;;
    *) fail "Kratos refused the request ($status): $(printf '%s' "$body" | sed -n 's/.*"reason":"\(\([^"\\]\|\\.\)*\)".*/\1/p')" ;;
  esac
}

ask() {
  printf '%s: ' "$1" >&2
  IFS= read -r answer || fail "no input"
  printf %s "$answer"
}

ask_password() {
  if [ -t 0 ]; then
    trap 'stty echo' EXIT
    trap 'exit 130' INT TERM
    stty -echo
  fi
  first=$(ask "Password (at least 8 characters)")
  echo >&2
  second=$(ask "Password again")
  echo >&2
  if [ -t 0 ]; then stty echo; fi
  [ "$first" = "$second" ] || fail "the passwords differ"
  [ "${#first}" -ge 8 ] || fail "the password needs at least 8 characters"
  password=$first
}

# JSON string literal.
quote() {
  printf '%s' "$1" | grep -q '[[:cntrl:]]' && fail "control characters are not allowed"
  printf '"%s"' "$(printf '%s' "$1" | sed 's/\\/\\\\/g; s/"/\\"/g')"
}

# The identity id behind a username or email.
find_id() {
  case $1 in
    *[!A-Za-z0-9_.@+-]* | "") fail "not a username or email" ;;
  esac
  identifier=$(printf %s "$1" | tr '[:upper:]' '[:lower:]' | sed 's/+/%2B/g; s/@/%40/g')
  found=$(api GET "/admin/identities?credentials_identifier=$identifier")
  id=$(printf '%s' "$found" | sed -n 's/^\[{"id":"\([0-9a-f-]*\)".*/\1/p')
  [ -n "$id" ] || fail "no account named $1"
}

# jsonpointer output is JSON; the CLI also logs every request to stderr.
field() { kratos get identity "$id" --format "jsonpointer=$1" 2>/dev/null; }

# create METADATA EMAIL USERNAME
create() {
  [ $# -eq 3 ] || usage
  metadata=$1 email=$2 username=$3
  ask_password
  # The person at this shell vouches for the address, so it counts as verified.
  created=$(api POST /admin/identities "{
    \"schema_id\": \"default\",
    \"traits\": {\"email\": $(quote "$email"), \"username\": $(quote "$username")},
    \"verifiable_addresses\": [{\"value\": $(quote "$email"), \"via\": \"email\", \"verified\": true, \"status\": \"completed\"}],
    \"metadata_public\": $metadata,
    \"credentials\": {\"password\": {\"config\": {\"password\": $(quote "$password")}}}
  }")
  id=$(printf '%s' "$created" | sed -n 's/^{"id":"\([0-9a-f-]*\)".*/\1/p')
  echo "Created $username (identity $id). Sign in with the username or the email."
}

password() {
  find_id "${1-}"
  ask_password
  api PUT "/admin/identities/$id" "{
    \"schema_id\": $(field /schema_id),
    \"state\": $(field /state),
    \"traits\": $(field /traits),
    \"metadata_public\": $(field /metadata_public),
    \"metadata_admin\": $(field /metadata_admin),
    \"credentials\": {\"password\": {\"config\": {\"password\": $(quote "$password")}}}
  }" >/dev/null
  (api DELETE "/admin/identities/$id/sessions" >/dev/null 2>&1) || true # none open
  echo "Changed the password of $1 and signed out every device."
}

reset_2fa() {
  find_id "${1-}"
  for kind in totp lookup_secret; do
    (api DELETE "/admin/identities/$id/credentials/$kind" >/dev/null 2>&1) || true # not set up
  done
  echo "Removed the second factor of $1. The password or passkey is enough until it is set up again."
}

command=${1-}
[ $# -gt 0 ] && shift
case $command in
  admin)
    # The role the app takes for an administrator; docker-compose.yml passes it on.
    role=$(quote "${ADMIN_ROLE_NAME:-admin}")
    create "{\"role\":$role}" "$@"
    ;;
  user) create null "$@" ;;
  password) password "$@" ;;
  reset-2fa) reset_2fa "$@" ;;
  *) usage ;;
esac
