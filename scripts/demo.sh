#!/usr/bin/env bash
# Runs LLM Open Harness on this machine for a demo.
#
#   scripts/demo.sh              one server binary with SQLite (needs Go; no
#                                Docker). Chat works; coding sessions can't
#                                run commands (no sandbox).
#   scripts/demo.sh --docker     the Docker Compose quick start
#                                (deploy/quickstart): Docker sandboxes, so
#                                coding sessions run commands, and a local
#                                Ollama model when no cloud key is set.
#
# Models are detected: Claude when ANTHROPIC_API_KEY is set, OpenAI when
# OPENAI_API_KEY is set, and Ollama (binary mode: a local Ollama at
# 127.0.0.1:11434 with a model pulled; Docker mode: started for you when no
# cloud key is set). Every one found is listed.
#
# Everything the demo keeps (database, generated config, the token pepper,
# the data key and the admin API key) is in .demo/ (HARNESS_DEMO_DIR), with
# owner-only permissions. --reset deletes it.
#
# Options:
#   --docker            use Docker Compose instead of the binary
#   --email ADDRESS     the admin account (default admin@example.com)
#   --port PORT         binary mode: listen on 127.0.0.1:PORT (default 8080)
#   --mfa MODE          two-step sign-in: off, optional (default) or required
#   --stop              Docker mode: stop the containers (data is kept)
#   --reset             delete the demo's data (and, with --docker, its containers and volumes)
#   -h, --help          this help
#
# Environment: ANTHROPIC_API_KEY, OPENAI_API_KEY, DEMO_ANTHROPIC_MODEL
# (default claude-sonnet-5-5), DEMO_OPENAI_MODEL (default gpt-5),
# DEMO_OLLAMA_URL (default http://127.0.0.1:11434), DEMO_OLLAMA_MODEL
# (binary mode: default the first model Ollama lists; Docker mode: default
# qwen3:8b, pulled on first start).
#
# For demos only: the server listens on 127.0.0.1, without TLS.
set -euo pipefail
umask 077

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DEMO_DIR="${HARNESS_DEMO_DIR:-$ROOT/.demo}"
MARKER=".harness-demo"
DOCKER=0 EMAIL="admin@example.com" PORT=8080 MFA="optional" ACTION="run"

die() { echo "demo: $*" >&2; exit 1; }
say() { echo "==> $*" >&2; }
usage() { sed -n '2,/^set -euo/p' "${BASH_SOURCE[0]}" | sed '$d' | sed 's/^# \{0,1\}//'; }

while [ $# -gt 0 ]; do
  case "$1" in
    --docker) DOCKER=1 ;;
    --email) EMAIL="${2:?--email needs an address}"; shift ;;
    --port) PORT="${2:?--port needs a number}"; shift ;;
    --mfa) MFA="${2:?--mfa needs off, optional or required}"; shift ;;
    --stop) ACTION="stop" ;;
    --reset) ACTION="reset" ;;
    -h|--help) usage; exit 0 ;;
    *) die "unknown option $1 (see --help)" ;;
  esac
  shift
done

case "$MFA" in off|optional|required) ;; *) die "--mfa must be off, optional or required" ;; esac
[[ "$PORT" =~ ^[0-9]{2,5}$ ]] && [ "$PORT" -ge 1024 ] && [ "$PORT" -le 65535 ] || die "--port must be 1024..65535"
[[ "$EMAIL" =~ ^[^@[:space:]\"\']+@[^@[:space:]\"\']+$ ]] || die "--email doesn't look like an email address"

QS="$ROOT/deploy/quickstart"
compose() {
  docker compose --project-directory "$QS" -f "$QS/compose.yaml" -f "$DEMO_DIR/compose.demo.yaml" "$@"
}

# ---------- stop / reset ----------

if [ "$ACTION" = "stop" ]; then
  [ "$DOCKER" = 1 ] || die "--stop is for --docker; stop the binary with Ctrl-C"
  [ -f "$DEMO_DIR/compose.demo.yaml" ] || die "no Docker demo in $DEMO_DIR"
  export HARNESS_TOKEN_PEPPER=unused HARNESS_DATA_KEY=unused
  compose --profile ollama down
  exit 0
fi

if [ "$ACTION" = "reset" ]; then
  [ -e "$DEMO_DIR" ] || { say "nothing to delete: $DEMO_DIR doesn't exist"; exit 0; }
  # Only ever delete a folder this script made.
  [ -f "$DEMO_DIR/$MARKER" ] || die "$DEMO_DIR wasn't made by this script; not deleting it"
  if [ -f "$DEMO_DIR/compose.demo.yaml" ] && command -v docker >/dev/null; then
    export HARNESS_TOKEN_PEPPER=unused HARNESS_DATA_KEY=unused
    compose --profile ollama down -v || true
    say "the sandbox workspaces folder /var/lib/llm-open-harness/workspaces is left in place"
  fi
  rm -rf -- "$DEMO_DIR"
  say "deleted $DEMO_DIR"
  exit 0
fi

# ---------- shared setup ----------

command -v openssl >/dev/null || die "openssl is needed to make secrets"
# The path goes into YAML and compose files.
[[ "$DEMO_DIR" =~ ^/[A-Za-z0-9._/\ +-]+$ ]] || die "HARNESS_DEMO_DIR must be an absolute path of letters, digits, spaces and . _ + - /"
if [ -e "$DEMO_DIR" ] && [ ! -f "$DEMO_DIR/$MARKER" ]; then
  die "$DEMO_DIR exists but wasn't made by this script; set HARNESS_DEMO_DIR to another folder"
fi
mkdir -p "$DEMO_DIR"
chmod 700 "$DEMO_DIR"
touch "$DEMO_DIR/$MARKER"

# secret NAME: a random 32-byte hex value kept in $DEMO_DIR/NAME, made once.
secret() {
  local f="$DEMO_DIR/$1"
  [ -s "$f" ] || openssl rand -hex 32 > "$f"
  chmod 600 "$f"
  cat "$f"
}
HARNESS_TOKEN_PEPPER="$(secret pepper)"
HARNESS_DATA_KEY="$(secret data-key)"
export HARNESS_TOKEN_PEPPER HARNESS_DATA_KEY

ANTHROPIC_MODEL="${DEMO_ANTHROPIC_MODEL:-claude-sonnet-5-5}"
OPENAI_MODEL="${DEMO_OPENAI_MODEL:-gpt-5}"
OLLAMA_URL="${DEMO_OLLAMA_URL:-http://127.0.0.1:11434}"
for v in "$ANTHROPIC_MODEL" "$OPENAI_MODEL" "${DEMO_OLLAMA_MODEL:-x}"; do
  [[ "$v" =~ ^[A-Za-z0-9._:/-]+$ ]] || die "model names may only contain letters, digits and . _ : / -"
done
[[ "$OLLAMA_URL" =~ ^http://(127\.0\.0\.1|localhost|\[::1\]):[0-9]+$ ]] || die "DEMO_OLLAMA_URL must be http://127.0.0.1:PORT or http://localhost:PORT"

PROVIDERS="" MODELS="" FOUND=""
add_cloud() {
  if [ -n "${ANTHROPIC_API_KEY:-}" ]; then
    PROVIDERS+="  - {name: anthropic, type: anthropic, api_key_env: ANTHROPIC_API_KEY}"$'\n'
    MODELS+="  - {alias: claude, provider: anthropic, model: \"$ANTHROPIC_MODEL\", max_tokens: 8192, context_window: 200000}"$'\n'
    FOUND+=" claude($ANTHROPIC_MODEL)"
  fi
  if [ -n "${OPENAI_API_KEY:-}" ]; then
    PROVIDERS+="  - {name: openai, type: openai, api_key_env: OPENAI_API_KEY}"$'\n'
    MODELS+="  - {alias: gpt, provider: openai, model: \"$OPENAI_MODEL\", max_tokens: 8192, context_window: 200000}"$'\n'
    FOUND+=" gpt($OPENAI_MODEL)"
  fi
}

# write_config FILE ADDR PUBLIC_URL DSN SANDBOX_BLOCK
write_config() {
  cat > "$1" <<EOF
# Made by scripts/demo.sh; it is rewritten on every start. For demos only.
server: {addr: "$2", public_url: "$3"}
database: {driver: sqlite, dsn: "$4"}
$5
auth:
  session_ttl: 12h
  mfa: {mode: $MFA}
encryption:
  key_env: HARNESS_DATA_KEY
providers:
${PROVIDERS}models:
${MODELS}
EOF
}

print_key() {
  say "admin: $EMAIL"
  say "API key (sign in with it; also in $DEMO_DIR/admin-key):"
  cat "$DEMO_DIR/admin-key"
}

# Bootstrap keys last 30 days at most: make a new one when the saved one is
# missing or older than 28 days.
need_key() { [ ! -s "$DEMO_DIR/admin-key" ] || [ -n "$(find "$DEMO_DIR/admin-key" -mtime +28)" ]; }

# keep_key: save the olh_k_ key from bootstrap's output on stdin.
keep_key() {
  local key
  key="$(grep -o 'olh_k_[A-Za-z0-9_-]*' | head -n1 || true)"
  [ -n "$key" ] || die "bootstrap printed no API key"
  printf '%s\n' "$key" > "$DEMO_DIR/admin-key"
  chmod 600 "$DEMO_DIR/admin-key"
}

# ---------- Docker Compose ----------

if [ "$DOCKER" = 1 ]; then
  command -v docker >/dev/null || die "Docker is needed for --docker"
  docker compose version >/dev/null 2>&1 || die "the Docker Compose plugin is needed for --docker"
  VERSION="${HARNESS_VERSION:-latest}"
  [[ "$VERSION" =~ ^[A-Za-z0-9._-]+$ ]] || die "HARNESS_VERSION must be an image tag such as 0.5.0 or latest"
  add_cloud
  PROFILE=()
  if [ -z "$MODELS" ]; then
    OLLAMA_MODEL="${DEMO_OLLAMA_MODEL:-qwen3:8b}"
    PROVIDERS+="  - {name: ollama, type: ollama, base_url: \"http://ollama:11434\", allow_insecure_http: true}"$'\n'
    MODELS+="  - {alias: local, provider: ollama, model: \"$OLLAMA_MODEL\", context_window: 32768}"$'\n'
    FOUND+=" local($OLLAMA_MODEL, Ollama in Docker)"
    PROFILE=(--profile ollama)
  fi
  # The server runs as user 10001 and reads this file: no secrets in it.
  write_config "$DEMO_DIR/harness.docker.yaml" "0.0.0.0:8080" "http://localhost:8080" "file:/data/harness.db" \
"sandbox:
  mode: docker
  image: ghcr.io/pcmerc/llm-open-harness/sandbox:$VERSION
  network: none
  workspace_root: /var/lib/llm-open-harness/workspaces"
  chmod 644 "$DEMO_DIR/harness.docker.yaml"
  cat > "$DEMO_DIR/compose.demo.yaml" <<EOF
# Made by scripts/demo.sh: the demo's config and data key on top of
# deploy/quickstart/compose.yaml.
services:
  harness:
    environment:
      HARNESS_DATA_KEY: \${HARNESS_DATA_KEY:?}
    volumes:
      - "$DEMO_DIR/harness.docker.yaml:/etc/harness/harness.yaml:ro"
EOF
  say "models:$FOUND"
  say "pulling the sandbox image"
  docker pull "ghcr.io/pcmerc/llm-open-harness/sandbox:$VERSION"
  compose "${PROFILE[@]}" up -d
  if [ ${#PROFILE[@]} -gt 0 ]; then
    say "pulling $OLLAMA_MODEL into Ollama (several GB the first time)"
    compose exec -T ollama ollama pull "$OLLAMA_MODEL"
  fi
  if need_key; then
    compose run --rm -T harness -config /etc/harness/harness.yaml bootstrap -email "$EMAIL" | keep_key
  fi
  echo
  print_key
  say "open http://localhost:8080 (stop: scripts/demo.sh --docker --stop; delete: scripts/demo.sh --docker --reset)"
  exit 0
fi

# ---------- single binary ----------

command -v go >/dev/null || die "Go is needed to build the server (or use --docker)"
add_cloud
if tags="$(curl -sf --max-time 2 "$OLLAMA_URL/api/tags" 2>/dev/null)"; then
  OLLAMA_MODEL="${DEMO_OLLAMA_MODEL:-}"
  if [ -z "$OLLAMA_MODEL" ]; then
    if command -v jq >/dev/null; then
      OLLAMA_MODEL="$(printf '%s' "$tags" | jq -r '.models[0].name // empty' 2>/dev/null || true)"
    else
      OLLAMA_MODEL="$(printf '%s' "$tags" | grep -o '"name"[[:space:]]*:[[:space:]]*"[^"]*"' | head -n1 | sed 's/.*"\([^"]*\)"$/\1/' || true)"
    fi
  fi
  if [[ "$OLLAMA_MODEL" =~ ^[A-Za-z0-9._:/-]+$ ]]; then
    PROVIDERS+="  - {name: ollama, type: ollama, base_url: \"$OLLAMA_URL\"}"$'\n'
    MODELS+="  - {alias: local, provider: ollama, model: \"$OLLAMA_MODEL\", context_window: 32768}"$'\n'
    FOUND+=" local($OLLAMA_MODEL, Ollama)"
  else
    say "Ollama is running but has no model: ollama pull qwen3:8b"
  fi
fi
[ -n "$MODELS" ] || die "no model found: set ANTHROPIC_API_KEY or OPENAI_API_KEY, or start Ollama with a model (ollama pull qwen3:8b), or use --docker"

if curl -s --max-time 1 -o /dev/null "http://127.0.0.1:$PORT/" 2>/dev/null; then
  die "something already listens on 127.0.0.1:$PORT (use --port)"
fi

say "building"
(cd "$ROOT" && go build -trimpath -o bin/ ./cmd/...)
mkdir -p "$DEMO_DIR/workspaces" "$DEMO_DIR/library"
write_config "$DEMO_DIR/harness.yaml" "127.0.0.1:$PORT" "http://localhost:$PORT" "file:$DEMO_DIR/harness.db" \
"sandbox: {mode: none, workspace_root: \"$DEMO_DIR/workspaces\"}
library: {root: \"$DEMO_DIR/library\"}"
say "models:$FOUND"
if need_key; then
  "$ROOT/bin/harness-server" -config "$DEMO_DIR/harness.yaml" bootstrap -email "$EMAIL" | keep_key
fi
echo
print_key
say "open http://localhost:$PORT (Ctrl-C stops it; scripts/demo.sh --reset deletes the demo's data)"
exec "$ROOT/bin/harness-server" -config "$DEMO_DIR/harness.yaml"
