#!/bin/sh
# Entry point of the bundled Kratos: derives everything that depends on the
# public address from TD_PUBLIC_URL, creates its secrets on the first start,
# migrates the database and starts the server.
set -eu
umask 077

base=${TD_PUBLIC_URL:?}
base=${base%/}
case $base in
  http://?* | https://?*) ;;
  *) echo "TD_PUBLIC_URL must start with https:// or http://" >&2; exit 1 ;;
esac
host=${base#*://}
case $host in
  */*) echo "TD_PUBLIC_URL must not contain a path" >&2; exit 1 ;;
esac
host=${host%%:*}

# The secrets sign cookies and encrypt stored second factors. They live next to
# the database and must be kept with it.
data=/var/lib/sqlite
random() { od -An -tx1 -N16 /dev/urandom | tr -d ' \n'; }
if [ ! -s "$data/secrets" ]; then
  printf '%s %s\n' "$(random)" "$(random)" > "$data/secrets.new"
  mv "$data/secrets.new" "$data/secrets"
fi
read -r SECRETS_COOKIE SECRETS_CIPHER < "$data/secrets"
export SECRETS_COOKIE SECRETS_CIPHER

export SERVE_PUBLIC_BASE_URL="$base/_auth/"
export SELFSERVICE_DEFAULT_BROWSER_RETURN_URL="$base/"
export SELFSERVICE_FLOWS_LOGIN_UI_URL="$base/login"
export SELFSERVICE_FLOWS_REGISTRATION_UI_URL="$base/login"
export SELFSERVICE_FLOWS_SETTINGS_UI_URL="$base/settings"
export SELFSERVICE_FLOWS_LOGOUT_AFTER_DEFAULT_BROWSER_RETURN_URL="$base/login"
export SELFSERVICE_METHODS_PASSKEY_CONFIG_RP_ID="$host"
export SELFSERVICE_METHODS_PASSKEY_CONFIG_RP_ORIGINS="$base"

config=/etc/kratos/kratos.yml
kratos migrate sql -e --yes -c "$config"
exec kratos serve -c "$config"
