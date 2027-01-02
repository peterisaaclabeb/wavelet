#!/usr/bin/env bash
# Installs, upgrades or uninstalls Wavelet on Linux and macOS (Windows: install.ps1).
#
# Asks how to install (or takes --mode), checks everything that mode needs, lists what is missing and stops,
# or installs and starts Wavelet. Running it again upgrades: settings and data are kept.
#
#   ./install.sh                                  ask
#   ./install.sh --mode docker-sqlite --yes       no questions
#
# Modes:
#   docker-sqlite    Docker, SQLite database (recommended: nothing else to install)
#   docker-postgres  Docker, your own PostgreSQL server
#   native           No Docker: built from source with Go, runs as a user service (systemd or launchd)
#   uninstall        Stops and removes the service (data is kept unless --purge)
#
# Options: --data-dir DIR  --port N  --database-url URL  --yes  --dry-run  --purge
#          --token (apps must send an API token; one is generated)  --no-token (they don't: the default)
#          --telegram-api-id ID --telegram-api-hash HASH (set up Telegram too; from my.telegram.org)
#          --transcribe (Docker: transcribe voice notes on this machine with whisper.cpp)
set -euo pipefail

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
MODE="" DATA_DIR="" PORT="" DATABASE_URL_IN="" TOKEN="" YES=0 DRY=0 PURGE=0 TG_ID="" TG_HASH="" TRANSCRIBE=0
SERVICE=wavelet
OS="$(uname -s)"

while [ $# -gt 0 ]; do
  case "$1" in
    --mode) MODE="$2"; shift ;;
    --data-dir) DATA_DIR="$2"; shift ;;
    --port) PORT="$2"; shift ;;
    --database-url) DATABASE_URL_IN="$2"; shift ;;
    --token) [ "$TOKEN" != 0 ] || { echo "use --token or --no-token, not both" >&2; exit 2; }; TOKEN=1 ;;
    --no-token) [ "$TOKEN" != 1 ] || { echo "use --token or --no-token, not both" >&2; exit 2; }; TOKEN=0 ;;
    --yes|-y) YES=1 ;;
    --dry-run) DRY=1 ;;
    --purge) PURGE=1 ;;
    --telegram-api-id) TG_ID="$2"; shift ;;
    --telegram-api-hash) TG_HASH="$2"; shift ;;
    --transcribe) TRANSCRIBE=1 ;;
    -h|--help) sed -n '2,19p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "unknown option: $1 (see --help)" >&2; exit 2 ;;
  esac
  shift
done

# ---------- helpers ----------

if [ -t 1 ]; then R=$'\e[31m' G=$'\e[32m' Y=$'\e[33m' C=$'\e[36m' D=$'\e[2m' N=$'\e[0m'; else R='' G='' Y='' C='' D='' N=''; fi
say() { printf '%s\n' "$*"; }
fail() { printf '%serror: %s%s\n' "$R" "$*" "$N" >&2; exit 1; }

ask() { # ask "question" default -> prints the answer
  if [ "$YES" = 1 ]; then printf '%s' "$2"; return; fi
  local a; read -r -p "$1 [$2] " a </dev/tty || true
  printf '%s' "${a:-$2}"
}

confirm() { # confirm "question" y|n
  if [ "$YES" = 1 ]; then [ "$2" = y ]; return; fi
  local hint="Y/n"; [ "$2" = n ] && hint="y/N"
  local a; read -r -p "$1 [$hint] " a </dev/tty || true
  a="${a:-$2}"; case "$a" in [yY]*) return 0 ;; *) return 1 ;; esac
}

step() { # step "description" command...
  local d="$1"; shift
  if [ "$DRY" = 1 ]; then say "  ${Y}would: $d${N}"; return 0; fi
  say "  $d"; "$@"
}

env_get() { # env_get file KEY
  [ -f "$1" ] || return 0
  sed -n "s/^[[:space:]]*$2[[:space:]]*=[[:space:]]*//p" "$1" | tr -d '\r' | tail -n 1
}

env_set() { # env_set file KEY value: replaces the KEY line or adds one, keeping the rest
  local file="$1" key="$2" val="$3" tmp
  tmp="$(mktemp)"
  if [ -f "$file" ] && grep -q "^[[:space:]]*${key}[[:space:]]*=" "$file"; then
    awk -v k="$key" -v v="$val" '$0 ~ "^[[:space:]]*" k "[[:space:]]*=" { print k "=" v; next } { print }' "$file" >"$tmp"
  else
    { [ -f "$file" ] && cat "$file"; printf '%s=%s\n' "$key" "$val"; } >"$tmp"
  fi
  cat "$tmp" >"$file" && rm -f "$tmp"
}

health() { # health port -> prints the JSON, fails when nothing answers
  local auth=() # ${auth[@]+...}: an empty array is "unbound" in macOS's bash 3.2
  [ -n "${API_TOKEN:-}" ] && auth=(-H "Authorization: Bearer $API_TOKEN")
  curl -fsS --max-time 3 ${auth[@]+"${auth[@]}"} "http://127.0.0.1:$1/api/health" 2>/dev/null
}

port_busy() {
  if command -v lsof >/dev/null 2>&1; then lsof -iTCP:"$1" -sTCP:LISTEN -n -P >/dev/null 2>&1
  elif command -v ss >/dev/null 2>&1; then grep -q LISTEN <<<"$(ss -ltn "sport = :$1" 2>/dev/null)"
  else (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null; fi
}

tcp_open() { # tcp_open host port
  if command -v nc >/dev/null 2>&1; then nc -z -w 3 "$1" "$2" >/dev/null 2>&1
  else timeout 3 bash -c "exec 3<>/dev/tcp/$1/$2" 2>/dev/null; fi
}

# ---------- what is there already ----------

for f in compose.yaml Dockerfile go.mod wavelet.env.example; do
  [ -f "$REPO/$f" ] || fail "run this from the Wavelet folder ($f is missing next to install.sh)"
done
REPO_ENV="$REPO/.env"

say ""; say "${C}Wavelet installer${N}"; say ""

if [ -z "$MODE" ]; then
  say "How do you want to install Wavelet?"
  say "  1) Docker, SQLite      recommended: nothing else to install"
  say "  2) Docker, PostgreSQL  use your own PostgreSQL server"
  say "  3) Native              no Docker: built with Go, runs as a user service"
  say "  4) Uninstall"
  case "$(ask "Choose" 1)" in
    1) MODE=docker-sqlite ;; 2) MODE=docker-postgres ;; 3) MODE=native ;; 4) MODE=uninstall ;;
    *) fail "unknown choice" ;;
  esac
fi
case "$MODE" in docker-sqlite|docker-postgres|native|uninstall) ;; *) fail "unknown mode '$MODE'" ;; esac
DOCKER=0; case "$MODE" in docker-*) DOCKER=1 ;; esac

if [ -z "$DATA_DIR" ]; then
  def="$(env_get "$REPO_ENV" WAVELET_DATA_DIR)"; def="${def:-$HOME/.wavelet}"
  if [ "$MODE" = uninstall ]; then DATA_DIR="$def"; else DATA_DIR="$(ask "Data folder (settings, database, media)" "$def")"; fi
fi
case "$DATA_DIR" in "~"*) DATA_DIR="$HOME${DATA_DIR#\~}" ;; esac
mkdir -p "$DATA_DIR" 2>/dev/null || true
DATA_DIR="$(cd "$DATA_DIR" 2>/dev/null && pwd || printf '%s' "$DATA_DIR")"
ENV_FILE="$DATA_DIR/wavelet.env"
EXISTING=0; [ -f "$ENV_FILE" ] && EXISTING=1
API_TOKEN="$(env_get "$ENV_FILE" API_TOKEN)"

if [ -z "$PORT" ]; then
  def="$(env_get "$REPO_ENV" WAVELET_PORT)"; def="${def:-8780}"
  listen="$(env_get "$ENV_FILE" LISTEN)"; [ -n "$listen" ] && [ "$MODE" = native ] && def="${listen##*:}"
  if [ "$MODE" = uninstall ]; then PORT="$def"; else PORT="$(ask "Local port" "$def")"; fi
fi
case "$PORT" in ''|*[!0-9]*) fail "the port must be a number" ;; esac

BIN="$DATA_DIR/bin/wavelet"
LOG="$DATA_DIR/wavelet.log"
UNIT="$HOME/.config/systemd/user/$SERVICE.service"
PLIST="$HOME/Library/LaunchAgents/dev.wavelet.plist"

native_installed() { [ -f "$UNIT" ] || [ -f "$PLIST" ]; }
docker_up() { command -v docker >/dev/null 2>&1 && [ -n "$(cd "$REPO" && docker compose ps -q 2>/dev/null)" ]; }

# ---------- uninstall ----------

if [ "$MODE" = uninstall ]; then
  if health "$PORT" >/dev/null; then
    auth=(); [ -n "$API_TOKEN" ] && auth=(-H "Authorization: Bearer $API_TOKEN")
    accounts="$(curl -fsS ${auth[@]+"${auth[@]}"} "http://127.0.0.1:$PORT/api/accounts" 2>/dev/null \
      | sed 's/{"account":"/\
/g' | sed -n '/"linked":true/s/".*//p' || true)"
    if [ -n "$accounts" ] && confirm "Unlink $(echo "$accounts" | wc -l | tr -d ' ') account(s) so they leave Linked devices on the phones?" y; then
      for a in $accounts; do step "unlink $a" curl -fsS -X DELETE ${auth[@]+"${auth[@]}"} "http://127.0.0.1:$PORT/api/accounts/$a" -o /dev/null; done
    fi
  fi
  if docker_up; then step "stop and remove the Docker container" bash -c "cd '$REPO' && docker compose down"; fi
  if [ -f "$UNIT" ]; then
    step "remove the systemd user service" bash -c "systemctl --user disable --now $SERVICE >/dev/null 2>&1; rm -f '$UNIT'; systemctl --user daemon-reload"
  fi
  if [ -f "$PLIST" ]; then
    step "remove the launchd agent" bash -c "launchctl unload '$PLIST' 2>/dev/null; rm -f '$PLIST'"
  fi
  if [ "$PURGE" = 1 ]; then
    say "${Y}This deletes $DATA_DIR: settings, database, WhatsApp device keys and media.${N}"
    typed=delete; [ "$YES" = 1 ] || read -r -p "Type 'delete' to confirm: " typed </dev/tty
    if [ "$typed" = delete ]; then step "delete $DATA_DIR" rm -rf "$DATA_DIR"; else say "Data kept."; fi
  else
    say "Data kept in $DATA_DIR (run with --purge to delete it)."
  fi
  say "${G}Uninstalled.${N}"; exit 0
fi

# ---------- PostgreSQL address ----------

if [ "$MODE" = docker-postgres ]; then
  DATABASE_URL="$DATABASE_URL_IN"
  cur="$(env_get "$ENV_FILE" DATABASE_URL)"
  [ -z "$DATABASE_URL" ] && case "$cur" in postgres*) DATABASE_URL="$cur" ;; esac
  if [ -z "$DATABASE_URL" ]; then
    say "PostgreSQL: create a database and user first, e.g."
    say "${D}  CREATE ROLE wavelet LOGIN PASSWORD 'choose-a-password'; CREATE DATABASE wavelet OWNER wavelet;${N}"
    say "${D}From inside Docker your computer is host.docker.internal.${N}"
    DATABASE_URL="$(ask "DATABASE_URL" "postgres://wavelet:PASSWORD@host.docker.internal:5432/wavelet?sslmode=disable")"
  fi
fi

# ---------- Telegram ----------

if [ "$MODE" != uninstall ]; then
  [ -z "$TG_ID" ] && TG_ID="$(env_get "$ENV_FILE" TELEGRAM_API_ID)"
  [ -z "$TG_HASH" ] && TG_HASH="$(env_get "$ENV_FILE" TELEGRAM_API_HASH)"
  if [ -z "$TG_ID$TG_HASH" ] && [ "$YES" = 0 ] && confirm "Set up Telegram too? (needs your own API ID from my.telegram.org)" n; then
    say "${D}On https://my.telegram.org, log in, open 'API development tools' and create an app (any name).${N}"
    TG_ID="$(ask "api_id" "")"
    read -r -s -p "api_hash (not shown): " TG_HASH </dev/tty || true
    say ""
  fi
fi

# ---------- voice-note transcription (Docker) ----------

if [ "$DOCKER" = 1 ] && [ "$MODE" != uninstall ]; then
  [ -n "$(env_get "$ENV_FILE" TRANSCRIBE_URL)" ] && TRANSCRIBE=1
  if [ "$TRANSCRIBE" = 0 ] && [ "$YES" = 0 ] && confirm "Transcribe voice notes on this machine? (downloads a ~550 MB speech model; about 30 s of CPU per voice note)" n; then
    TRANSCRIBE=1
  fi
fi

# ---------- API token (off unless asked for) ----------

if [ -z "$TOKEN" ] && [ -z "$API_TOKEN" ] && [ "$YES" = 0 ] && confirm "Require an API token? (only apps you give it to can use Wavelet; without it, any program on this computer can)" n; then
  TOKEN=1
fi

# ---------- checks ----------

PROBLEMS=()
check() { # check ok|fail "what" "fix"
  if [ "$1" = ok ]; then say "  ${G}[ok]${N}   $2"; else say "  ${R}[fail]${N} $2"; PROBLEMS+=("$2 -> $3"); fi
}
okif() { if "$@" >/dev/null 2>&1; then echo ok; else echo fail; fi }

say ""; say "Checking what '$MODE' needs:"
check "$(okif bash -c "mkdir -p '$DATA_DIR' && touch '$DATA_DIR/.write-test' && rm '$DATA_DIR/.write-test'")" \
  "data folder $DATA_DIR is writable" "choose another folder with --data-dir"
if port_busy "$PORT" && ! health "$PORT" >/dev/null; then
  check fail "port $PORT is free (or used by Wavelet)" "stop what uses port $PORT, or choose another with --port"
else
  check ok "port $PORT is free (or used by Wavelet)"
fi
check "$(okif command -v curl)" "curl is installed" "install curl with your package manager"

if [ "$DOCKER" = 1 ]; then
  if command -v docker >/dev/null 2>&1; then
    check ok "Docker is installed"
    check "$(okif docker info)" "Docker is running (and you may use it)" \
      "start Docker; on Linux also: sudo usermod -aG docker \$USER, then log in again"
    check "$(okif docker compose version)" "Docker Compose v2 is available" "install the docker-compose-plugin package (or update Docker Desktop)"
    cur="$(env_get "$REPO_ENV" WAVELET_DATA_DIR)"
    if [ -n "$cur" ] && [ "$cur" != "$DATA_DIR" ] && docker_up; then
      check fail "the running Docker Wavelet uses this data folder" "it uses $cur; choose that folder, or uninstall it first"
    fi
  else
    check fail "Docker is installed" "install Docker: https://docs.docker.com/engine/install/ (macOS: Docker Desktop)"
  fi
  native_installed && check fail "no native Wavelet is installed" "run: ./install.sh --mode uninstall (keeps your data), then install again"
fi

if [ "$MODE" = docker-postgres ]; then
  if [[ "$DATABASE_URL" =~ ^postgres(ql)?://[^:/@]+(:[^@]*)?@([^:/?]+)(:([0-9]+))?/[^?]+ ]] && [[ "$DATABASE_URL" != *PASSWORD@* ]]; then
    check ok "DATABASE_URL is a complete postgres:// address"
    pg_host="${BASH_REMATCH[3]}" pg_port="${BASH_REMATCH[5]:-5432}"
    [ "$pg_host" = host.docker.internal ] && pg_host=127.0.0.1
    check "$(okif tcp_open "$pg_host" "$pg_port")" "PostgreSQL answers on $pg_host:$pg_port" \
      "start PostgreSQL, or check the host and port; it must also accept connections from the Docker network (listen_addresses, pg_hba.conf)"
  else
    check fail "DATABASE_URL is a complete postgres:// address" "use postgres://user:password@host:5432/database?sslmode=disable"
  fi
fi

if [ "$MODE" = native ]; then
  need="$(sed -n 's/^go \([0-9.]*\).*/\1/p' "$REPO/go.mod")"
  have="none"
  command -v go >/dev/null 2>&1 && have="$(go env GOVERSION | sed 's/^go//; s/[^0-9.].*//')"
  if [ "$have" != none ] && [ "$(printf '%s\n%s\n' "$need" "$have" | sort -V | head -n 1)" = "$need" ]; then
    check ok "Go $need or newer (found: $have)"
  else
    check fail "Go $need or newer (found: $have)" "install Go: https://go.dev/dl/"
  fi
  case "$OS" in
    Linux) check "$(okif systemctl --user show-environment)" "systemd user services are available" \
             "use a Docker mode, or run '$BIN serve --config $ENV_FILE' from your own service manager" ;;
    Darwin) check "$(okif command -v launchctl)" "launchd is available" "macOS's launchctl is needed" ;;
    *) check fail "a supported system for the native service (found $OS)" "use a Docker mode" ;;
  esac
  case "$(env_get "$ENV_FILE" DATABASE_URL)" in
    *host.docker.internal*) check fail "DATABASE_URL works outside Docker" "in $ENV_FILE change host.docker.internal to localhost" ;;
  esac
  cur="$(env_get "$REPO_ENV" WAVELET_DATA_DIR)"
  if [ "$cur" = "$DATA_DIR" ] && docker_up; then
    check fail "the Docker Wavelet using this data folder is not running" "run: ./install.sh --mode uninstall (keeps your data), then install again"
  fi
fi

if [ -n "$TG_ID$TG_HASH" ]; then
  if [[ "$TG_ID" =~ ^[0-9]+$ ]] && [[ "$TG_HASH" =~ ^[0-9a-fA-F]{32}$ ]]; then
    check ok "Telegram API ID and hash look right"
  else
    check fail "Telegram API ID and hash look right" "api_id is a number and api_hash 32 letters and digits, as my.telegram.org shows them"
  fi
fi

if [ ${#PROBLEMS[@]} -gt 0 ]; then
  say ""; say "${R}Can't install yet. Fix these, then run the installer again:${N}"
  for p in "${PROBLEMS[@]}"; do say "${R}  - $p${N}"; done
  exit 1
fi

# ---------- plan ----------

VERSION="$(git -C "$REPO" describe --always --tags --dirty 2>/dev/null || echo dev)"
case "$VERSION" in v[0-9]*) VERSION="${VERSION#v}" ;; esac # v0.1.0 -> 0.1.0, as in the released binaries
say ""; say "${C}Ready to install:${N}"
say "  mode:     $MODE"
say "  data:     $DATA_DIR$([ "$EXISTING" = 1 ] && echo '  (existing settings are kept)')"
say "  address:  http://127.0.0.1:$PORT  (HTTP API /api, MCP /mcp)"
say "  version:  $VERSION"
confirm "Install now?" y || { say "Nothing was changed."; exit 0; }
say ""

# ---------- settings ----------

[ "$EXISTING" = 1 ] || step "create $ENV_FILE" bash -c "cp '$REPO/wavelet.env.example' '$ENV_FILE' && chmod 600 '$ENV_FILE'"
set_setting() { step "set $1 in $ENV_FILE" env_set "$ENV_FILE" "$1" "$2"; }
[ "$MODE" = docker-postgres ] && set_setting DATABASE_URL "$DATABASE_URL"
if [ "$MODE" = docker-sqlite ]; then
  case "$(env_get "$ENV_FILE" DATABASE_URL)" in postgres*) say "  ${Y}note: $ENV_FILE uses PostgreSQL; keeping it (edit DATABASE_URL to switch)${N}" ;; esac
fi
if [ "$DOCKER" = 1 ]; then
  [ -n "$(env_get "$ENV_FILE" HOST_MEDIA_DIR)" ] || set_setting HOST_MEDIA_DIR "$DATA_DIR/media"
else
  [ -n "$(env_get "$ENV_FILE" DATABASE_URL)" ] || set_setting DATABASE_URL "sqlite://$DATA_DIR/wavelet.db"
  set_setting MEDIA_DIR "$DATA_DIR/media"
  set_setting HOST_MEDIA_DIR ""
  set_setting LISTEN "127.0.0.1:$PORT" # local only: without Docker nothing else guards the port
fi
if [ -n "$TG_ID" ] && [ "$TG_ID" != "$(env_get "$ENV_FILE" TELEGRAM_API_ID)" ]; then set_setting TELEGRAM_API_ID "$TG_ID"; fi
if [ -n "$TG_HASH" ] && [ "$TG_HASH" != "$(env_get "$ENV_FILE" TELEGRAM_API_HASH)" ]; then
  step "set TELEGRAM_API_HASH in $ENV_FILE" env_set "$ENV_FILE" TELEGRAM_API_HASH "$TG_HASH"
fi
if [ "$DOCKER" = 1 ] && [ "$TRANSCRIBE" = 1 ] && [ -z "$(env_get "$ENV_FILE" TRANSCRIBE_URL)" ]; then
  set_setting TRANSCRIBE_URL "http://whisper:8080/inference"
fi
if [ "$TOKEN" = 1 ] && [ -z "$API_TOKEN" ]; then
  API_TOKEN="$(head -c 24 /dev/urandom | base64 | tr '+/' '-_' | tr -d '=\n')"
  step "set API_TOKEN in $ENV_FILE" env_set "$ENV_FILE" API_TOKEN "$API_TOKEN"
elif [ "$TOKEN" = 0 ] && [ -n "$API_TOKEN" ]; then
  API_TOKEN=""
  step "remove API_TOKEN from $ENV_FILE" env_set "$ENV_FILE" API_TOKEN ""
fi

# ---------- install ----------

if [ "$DOCKER" = 1 ]; then
  write_repo_env() {
    env_set "$REPO_ENV" WAVELET_DATA_DIR "$DATA_DIR"
    env_set "$REPO_ENV" WAVELET_PORT "$PORT"
    env_set "$REPO_ENV" WAVELET_VERSION "$VERSION"
    [ "$TRANSCRIBE" = 1 ] && env_set "$REPO_ENV" COMPOSE_PROFILES transcribe
    if [ -z "$(env_get "$REPO_ENV" TZ)" ]; then
      tz="$(readlink /etc/localtime 2>/dev/null | sed 's#.*/zoneinfo/##' || true)"
      [ -n "$tz" ] && env_set "$REPO_ENV" TZ "$tz"
    fi
    return 0
  }
  step "write $REPO_ENV" write_repo_env
  step "build and start the container (the first build takes a few minutes)" bash -c "cd '$REPO' && docker compose up -d --build"
else
  step "build $BIN" bash -c "mkdir -p '$DATA_DIR/bin' && cd '$REPO' && CGO_ENABLED=0 go build -trimpath -ldflags '-s -w -X main.version=$VERSION' -o '$BIN' ."
  if [ "$OS" = Linux ]; then
    write_unit() {
      mkdir -p "$(dirname "$UNIT")"
      cat >"$UNIT" <<EOF
[Unit]
Description=Wavelet: self-hosted WhatsApp connector
After=network-online.target
Wants=network-online.target

[Service]
ExecStart="$BIN" serve --config "$ENV_FILE"
Restart=on-failure
RestartSec=10

[Install]
WantedBy=default.target
EOF
      systemctl --user daemon-reload
      systemctl --user enable "$SERVICE" >/dev/null 2>&1
      systemctl --user restart "$SERVICE"
      # Keep running after you log out (and start at boot). Needs permission on some systems.
      loginctl enable-linger "${USER:-$(id -un)}" >/dev/null 2>&1 || say "  ${Y}note: run 'sudo loginctl enable-linger ${USER:-$(id -un)}' so Wavelet keeps running when you log out${N}"
    }
    step "install and start the systemd user service '$SERVICE'" write_unit
  else
    write_plist() {
      mkdir -p "$(dirname "$PLIST")"
      cat >"$PLIST" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>dev.wavelet</string>
  <key>ProgramArguments</key><array>
    <string>$BIN</string><string>serve</string><string>--config</string><string>$ENV_FILE</string>
  </array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>WorkingDirectory</key><string>$DATA_DIR</string>
  <key>StandardOutPath</key><string>$LOG</string>
  <key>StandardErrorPath</key><string>$LOG</string>
</dict></plist>
EOF
      launchctl unload "$PLIST" 2>/dev/null || true
      launchctl load -w "$PLIST"
    }
    step "install and start the launchd agent 'dev.wavelet'" write_plist
  fi
fi

if [ "$DRY" = 1 ]; then say ""; say "${Y}Dry run: nothing was changed.${N}"; exit 0; fi

# ---------- wait until it answers ----------

ok=""
for _ in $(seq 1 45); do sleep 2; if ok="$(health "$PORT")"; then break; fi; ok=""; done
if [ -z "$ok" ]; then
  if [ "$DOCKER" = 1 ]; then fail "Wavelet didn't answer on port $PORT. See: docker compose logs wavelet"; fi
  if [ "$OS" = Linux ]; then fail "Wavelet didn't answer on port $PORT. See: journalctl --user -u $SERVICE"; fi
  fail "Wavelet didn't answer on port $PORT. See: $LOG"
fi
say ""; say "${G}Wavelet is running on http://127.0.0.1:$PORT${N} ($ok)"
if [ "$TOKEN" = 1 ]; then say "${Y}API token (also in $ENV_FILE): $API_TOKEN${N}"
elif [ -n "$API_TOKEN" ]; then say "API token: required (it is in $ENV_FILE; --no-token turns it off)"
else say "API token: not required (--token turns it on)"; fi

if [ "$DOCKER" = 1 ]; then CLI="docker compose exec wavelet wavelet"; else CLI="$BIN --config $ENV_FILE"; fi
say ""
say "Manage it with:"
say "  $CLI status            accounts and their state"
say "  $CLI link <number>     link a WhatsApp number"
[ -n "$TG_ID" ] && say "  $CLI link --telegram   link a Telegram account (QR code, or add a number for a login code)"
say "  $CLI unlink <number>   remove one"
say "  or the HTTP API: http://127.0.0.1:$PORT/api/accounts (see README)"
header=""
if [ "$TOKEN" = 1 ]; then header=" --header \"Authorization: Bearer $API_TOKEN\""
elif [ -n "$API_TOKEN" ]; then header=' --header "Authorization: Bearer <API token>"'; fi
say "Claude Code: claude mcp add --transport http wavelet http://127.0.0.1:$PORT/mcp -s user$header"

if [ "$YES" = 0 ] && confirm "Link a WhatsApp number now?" y; then
  if [ "$DOCKER" = 1 ]; then (cd "$REPO" && docker compose exec wavelet wavelet link); else "$BIN" --config "$ENV_FILE" link; fi
fi
if [ "$YES" = 0 ] && [ -n "$TG_ID" ] && confirm "Link a Telegram account now?" y; then
  if [ "$DOCKER" = 1 ]; then (cd "$REPO" && docker compose exec wavelet wavelet link --telegram); else "$BIN" --config "$ENV_FILE" link --telegram; fi
fi
