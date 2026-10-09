#!/bin/sh
set -eu

REPO_URL=${REPLAYVOD_REPO:-${REPLAYVOD_REPO_URL:-https://github.com/befabri/replayvod.git}}
DEFAULT_INSTALL_DIR=${HOME:-.}/replayvod
TTY_STTY=

umask 077

restore_tty() {
  if [ -n "${TTY_STTY:-}" ]; then
    stty "$TTY_STTY" < /dev/tty 2>/dev/null || true
    printf '\n' > /dev/tty
    TTY_STTY=
  fi
}

cleanup() {
  rm -f server/.env.tmp.$$ 2>/dev/null || true
  restore_tty
}

abort_secret_prompt() {
  restore_tty
  exit 130
}

trap cleanup EXIT

need() {
  if ! command -v "$1" >/dev/null 2>&1; then
    printf 'replayvod install: missing required command: %s\n' "$1" >&2
    exit 1
  fi
}

secret() {
  if command -v openssl >/dev/null 2>&1; then
    openssl rand -hex 32
  else
    need dd
    need od
    dd if=/dev/urandom bs=32 count=1 2>/dev/null | od -An -tx1 | tr -d ' \n'
  fi
}

has_tty() {
  set +e
  ( : < /dev/tty > /dev/tty ) 2>/dev/null
  ok=$?
  set -e
  return "$ok"
}

get_env() {
  key=$1
  if [ ! -f server/.env ]; then
    return 0
  fi
  line=$(grep -E "^$key=" server/.env 2>/dev/null | tail -n 1 || true)
  value=${line#*=}
  printf '%s' "$value" | sed 's/[[:space:]]#.*$//' | sed 's/^[[:space:]]*//; s/[[:space:]]*$//'
}

set_env() {
  key=$1
  value=$2
  tmp=server/.env.tmp.$$
  awk -v key="$key" -v value="$value" '
    BEGIN { done = 0 }
    $0 ~ "^" key "=" {
      print key "=" value
      done = 1
      next
    }
    { print }
    END {
      if (!done) print key "=" value
    }
  ' server/.env >"$tmp"
  mv "$tmp" server/.env
  chmod 600 server/.env
}

prompt_env() {
  key=$1
  label=$2
  if [ -n "$(get_env "$key")" ] || ! has_tty; then
    return
  fi
  printf '%s: ' "$label" >/dev/tty
  IFS= read -r value </dev/tty || value=
  if [ -n "$value" ]; then
    set_env "$key" "$value"
  fi
}

prompt_with_default() {
  label=$1
  default=$2
  if ! has_tty; then
    printf '%s' "$default"
    return
  fi
  printf '%s [%s]: ' "$label" "$default" >/dev/tty
  IFS= read -r value </dev/tty || value=
  if [ -z "$value" ]; then
    value=$default
  fi
  printf '%s' "$value"
}

prompt_optional() {
  label=$1
  if ! has_tty; then
    return
  fi
  printf '%s: ' "$label" >/dev/tty
  IFS= read -r value </dev/tty || value=
  printf '%s' "$value"
}

expand_home_path() {
  case "$1" in
    '~')
      printf '%s' "${HOME:-.}"
      ;;
    ~/*)
      printf '%s/%s' "${HOME:-.}" "${1#~/}"
      ;;
    *)
      printf '%s' "$1"
      ;;
  esac
}

prompt_profile() {
  default=$1
  if [ -z "$default" ]; then
    default=sqlite
  fi
  if ! has_tty; then
    printf '%s' "$default"
    return
  fi

  while :; do
    printf 'Database profile (sqlite/postgres) [%s]: ' "$default" >/dev/tty
    IFS= read -r value </dev/tty || value=
    if [ -z "$value" ]; then
      value=$default
    fi
    case "$value" in
      sqlite | 1)
        printf 'sqlite'
        return
        ;;
      postgres | 2)
        printf 'postgres'
        return
        ;;
      *)
        printf "Please enter 'sqlite' or 'postgres'.\n" >/dev/tty
        ;;
    esac
  done
}

prompt_yes_no() {
  label=$1
  default=$2
  if ! has_tty; then
    printf '%s' "$default"
    return
  fi

  case "$default" in
    1) suffix='Y/n' ;;
    *) suffix='y/N' ;;
  esac

  while :; do
    printf '%s [%s]: ' "$label" "$suffix" >/dev/tty
    IFS= read -r value </dev/tty || value=
    case "$value" in
      '')
        printf '%s' "$default"
        return
        ;;
      y | Y | yes | YES | Yes)
        printf '1'
        return
        ;;
      n | N | no | NO | No)
        printf '0'
        return
        ;;
      *)
        printf "Please answer 'y' or 'n'.\n" >/dev/tty
        ;;
    esac
  done
}

prompt_secret_env() {
  key=$1
  label=$2
  if [ -n "$(get_env "$key")" ] || ! has_tty; then
    return
  fi

  printf '%s: ' "$label" >/dev/tty
  TTY_STTY=$(stty -g < /dev/tty 2>/dev/null || true)
  if [ -n "$TTY_STTY" ]; then
    stty -echo < /dev/tty 2>/dev/null || true
    trap abort_secret_prompt INT TERM HUP
  fi

  IFS= read -r value </dev/tty || value=
  if [ -n "$TTY_STTY" ]; then
    restore_tty
    trap - INT TERM HUP
  fi

  if [ -n "$value" ]; then
    set_env "$key" "$value"
  fi
}

resolve_latest_tag() {
  # Highest-versioned v* tag on the remote, or empty if none exist yet.
  git ls-remote --tags --refs --sort=-v:refname "$REPO_URL" 2>/dev/null \
    | awk -F/ '$NF ~ /^v[0-9]/ { print $NF; exit }'
}

origin_is_replayvod() {
  origin=$1
  case "$origin" in
    "$REPO_URL" | https://github.com/befabri/replayvod | https://github.com/befabri/replayvod.git | git@github.com:befabri/replayvod.git)
      return 0
      ;;
    *)
      return 1
      ;;
  esac
}

compose_plugin_available() {
  docker compose version >/dev/null 2>&1
}

compose_v1_available() {
  command -v docker-compose >/dev/null 2>&1 && docker-compose version >/dev/null 2>&1
}

compose_run() {
  if [ "$COMPOSE_BIN" = docker-compose ]; then
    docker-compose "$@"
  else
    docker compose "$@"
  fi
}

compose_command_text() {
  if [ "$COMPOSE_BIN" = docker-compose ]; then
    printf 'docker-compose --env-file server/.env --profile %s %s' "$PROFILE" "$*"
  else
    printf 'docker compose --env-file server/.env --profile %s %s' "$PROFILE" "$*"
  fi
}

# owner_setup_link prints the owner setup link from the server's latest start,
# or nothing when that start logged none because the server has an owner. An
# earlier start's link may already be claimed, so only the latest start counts.
# It fails when the server has not finished starting in time.
owner_setup_link() {
  esc=$(printf '\033')
  waited=0
  while :; do
    latest=$(compose_run --env-file server/.env --profile "$PROFILE" logs --no-color "replayvod-$PROFILE" 2>/dev/null |
      sed "s/${esc}\[[0-9;]*m//g" |
      awk '/Server starting/ { start = "" } { start = start $0 "\n" } END { printf "%s", start }')
    case $latest in
      *'Server started'*)
        printf '%s\n' "$latest" | sed -n 's/.*Owner setup link.*url=\([^[:space:]]*\).*/\1/p' | tail -n 1
        return 0
        ;;
    esac
    [ "$waited" -lt "${REPLAYVOD_START_TIMEOUT:-60}" ] || return 1
    sleep 1
    waited=$((waited + 1))
  done
}

need git
need docker

if compose_plugin_available; then
  COMPOSE_BIN=docker
elif compose_v1_available; then
  COMPOSE_BIN=docker-compose
else
  printf 'replayvod install: Docker Compose is required (docker compose or docker-compose).\n' >&2
  exit 1
fi

INSTALL_DIR=$(expand_home_path "$(prompt_with_default 'Install directory' "$DEFAULT_INSTALL_DIR")")
REF=$(prompt_optional 'Version tag or branch (empty = latest release)')

# Track the latest release tag by default so the cloned source matches the
# published :latest image. Falls back to main until the first tag is cut.
if [ -z "$REF" ]; then
  REF=$(resolve_latest_tag)
fi
if [ -z "$REF" ]; then
  REF=main
  printf 'replayvod install: no release tags found; using %s.\n' "$REF" >&2
fi

if [ -d "$INSTALL_DIR/.git" ]; then
  origin=$(git -C "$INSTALL_DIR" remote get-url origin 2>/dev/null || true)
  if ! origin_is_replayvod "$origin"; then
    printf 'replayvod install: existing checkout origin is not ReplayVOD: %s\n' "$origin" >&2
    exit 1
  fi
  if [ -n "$(git -C "$INSTALL_DIR" status --porcelain)" ]; then
    printf 'replayvod install: existing checkout has local changes; skipping update to %s.\n' "$REF" >&2
  else
    git -C "$INSTALL_DIR" fetch --depth=1 origin "$REF"
    git -C "$INSTALL_DIR" checkout --quiet --detach FETCH_HEAD
  fi
elif [ -e "$INSTALL_DIR" ]; then
  printf 'replayvod install: %s exists and is not a git checkout.\n' "$INSTALL_DIR" >&2
  exit 1
else
  git clone --depth=1 --branch "$REF" "$REPO_URL" "$INSTALL_DIR"
fi

cd "$INSTALL_DIR"

if [ ! -f server/.env ]; then
  cp server/.env.example server/.env
  chmod 600 server/.env
else
  chmod 600 server/.env
fi

if [ -z "$(get_env SESSION_SECRET)" ]; then
  set_env SESSION_SECRET "$(secret)"
fi

PROFILE=$(prompt_profile "$(get_env COMPOSE_PROFILES)")
case "$PROFILE" in
  sqlite | postgres) ;;
  *)
    printf "replayvod install: COMPOSE_PROFILES must be 'sqlite' or 'postgres' (got '%s').\n" "$PROFILE" >&2
    exit 1
    ;;
esac
set_env COMPOSE_PROFILES "$PROFILE"

public_base_default=$(get_env PUBLIC_BASE_URL)
if [ -z "$public_base_default" ]; then
  public_base_default=http://localhost:8080
fi
public_base=$(prompt_with_default 'Public URL for ReplayVOD' "$public_base_default")
set_env PUBLIC_BASE_URL "$public_base"

prompt_env TWITCH_CLIENT_ID 'Twitch Client ID'
prompt_secret_env TWITCH_SECRET 'Twitch Client Secret'

if [ -z "$(get_env TWITCH_CLIENT_ID)" ] || [ -z "$(get_env TWITCH_SECRET)" ]; then
  cat >&2 <<EOF

ReplayVOD is downloaded and server/.env was created.
Fill these values in server/.env: TWITCH_CLIENT_ID, TWITCH_SECRET.

Then run:

  $(compose_command_text up -d)

EOF
  exit 1
fi

START_CONTAINERS=$(prompt_yes_no 'Start containers now' 1)
if [ "$START_CONTAINERS" != 1 ]; then
  printf 'ReplayVOD is ready. Start it with:\n\n  %s\n' "$(compose_command_text up -d)" >&2
  exit 0
fi

if ! docker info >/dev/null 2>&1; then
  printf 'ReplayVOD is ready, but the Docker daemon is not reachable. Start it with:\n\n  %s\n' "$(compose_command_text up -d)" >&2
  exit 0
fi

if ! compose_run --env-file server/.env --profile "$PROFILE" pull; then
  printf 'replayvod install: image pull failed; continuing with any local image Docker can use.\n' >&2
fi
compose_run --env-file server/.env --profile "$PROFILE" up -d
base_url=$(get_env PUBLIC_BASE_URL)
if [ -z "$base_url" ]; then
  base_url=http://localhost:8080
fi
printf '\nReplayVOD is starting at %s\n' "$base_url"
if [ -z "$(get_env OWNER_TWITCH_ID)" ]; then
  if link=$(owner_setup_link); then
    if [ -n "$link" ]; then
      printf '\nThe first Twitch sign-in within 10 minutes of startup becomes owner. After that, open this one-time owner setup link to claim the server:\n\n  %s\n' "$link"
    fi
  else
    printf '\nReplayVOD has not finished starting. Until someone claims the server, its log holds a one-time owner setup link:\n\n  %s\n' "$(compose_command_text logs "replayvod-$PROFILE")"
  fi
fi
