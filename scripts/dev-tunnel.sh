#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT_DIR"

LISTEN_ADDR="${LISTEN_ADDR:-127.0.0.1:8443}"
RUN_DIR="$ROOT_DIR/.run"
mkdir -p "$RUN_DIR"

# 1. 编译最新二进制
echo "[1/4] Building deepai-gemini-app..."
mkdir -p "$ROOT_DIR/bin"
go build -o "$ROOT_DIR/bin/deepai-gemini-app" ./cmd/deepai-gemini-app

# 2. 准备登录密码哈希（可提前 export DEEPAI_MCP_PASSWORD_HASH 跳过交互输入）
if [[ -z "${DEEPAI_MCP_PASSWORD_HASH:-}" ]]; then
  read -r -s -p "Set OAuth login password for user 'admin': " PLAIN_PW
  echo
  if [[ -z "$PLAIN_PW" ]]; then
    echo "error: password cannot be empty" >&2
    exit 1
  fi
  export DEEPAI_MCP_PASSWORD_HASH="$("$ROOT_DIR/bin/deepai-gemini-app" hash-password --password "$PLAIN_PW")"
  unset PLAIN_PW
fi

CF_PID=""
cleanup() {
  if [[ -n "$CF_PID" ]] && kill -0 "$CF_PID" 2>/dev/null; then
    echo -e "\nStopping cloudflared (pid $CF_PID)..."
    kill "$CF_PID" 2>/dev/null || true
    wait "$CF_PID" 2>/dev/null || true
  fi
}
trap cleanup EXIT INT TERM

# 3. 启动 cloudflared（若已配置固定域名可传 PUBLIC_BASE_URL=https://mcp.yourdomain.com）
if [[ -z "${PUBLIC_BASE_URL:-}" ]]; then
  echo "[2/4] Starting cloudflared quick tunnel -> http://$LISTEN_ADDR ..."
  CF_LOG="$RUN_DIR/cloudflared.log"
  : > "$CF_LOG"
  cloudflared tunnel --url "http://$LISTEN_ADDR" --no-autoupdate >"$CF_LOG" 2>&1 &
  CF_PID=$!

  for _ in $(seq 1 40); do
    PUBLIC_BASE_URL="$(grep -Eo 'https://[a-z0-9-]+\.trycloudflare\.com' "$CF_LOG" | head -n 1 || true)"
    if [[ -n "$PUBLIC_BASE_URL" ]]; then
      break
    fi
    if ! kill -0 "$CF_PID" 2>/dev/null; then
      echo "cloudflared exited unexpectedly:" >&2
      cat "$CF_LOG" >&2
      exit 1
    fi
    sleep 0.5
  done

  if [[ -z "$PUBLIC_BASE_URL" ]]; then
    echo "Timed out waiting for trycloudflare.com URL. Log:" >&2
    cat "$CF_LOG" >&2
    exit 1
  fi
fi

DEEPAI_ROOT="${DEEPAI_ROOT:-$(dirname "$ROOT_DIR")/deepai}"

# 4. 生成临时开发配置
DEV_CFG="$RUN_DIR/config.dev.yaml"
cat > "$DEV_CFG" <<YAML
server:
  listen: "$LISTEN_ADDR"
  public_base_url: "$PUBLIC_BASE_URL"
  session_idle_ttl: "30m"
  max_output_bytes: 51200
  context_window: 128000

oauth:
  db_path: "$RUN_DIR/state.db"
  access_token_ttl: "1h"
  refresh_token_ttl: "720h"
  auth_code_ttl: "60s"
  username: "admin"
  password_hash_env: "DEEPAI_MCP_PASSWORD_HASH"
  totp_secret_env: "DEEPAI_MCP_TOTP_SECRET"

scrub_secret_envs:
  - "GH_TOKEN"
  - "DEEPAI_MCP_TOTP_SECRET"

default_workspace: "deepai"

workspaces:
  deepai:
    root: "$DEEPAI_ROOT"
    allow_write: true
    allow_exec: true
    deny_paths:
      - ".env"
      - ".env.*"
      - "*.pem"
      - "*.key"
      - ".git/config"
  deepai-gemini-app:
    root: "$ROOT_DIR"
    allow_write: true
    allow_exec: true
    deny_paths:
      - ".env"
      - ".env.*"
      - "*.pem"
      - "*.key"
      - ".git/config"
      - ".run"
YAML

echo "[3/4] Tunnel ready!"
echo "================================================================"
echo "  Public Base URL : $PUBLIC_BASE_URL"
echo "  Discovery URL   : $PUBLIC_BASE_URL/.well-known/oauth-authorization-server"
echo "  MCP Readonly    : $PUBLIC_BASE_URL/mcp/readonly"
echo "  MCP Full (R/W)  : $PUBLIC_BASE_URL/mcp"
echo "  OAuth Username  : admin"
echo "================================================================"
echo "[4/4] Starting deepai-gemini-app (Ctrl+C to stop both)..."

exec "$ROOT_DIR/bin/deepai-gemini-app" serve --config "$DEV_CFG"
