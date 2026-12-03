#!/usr/bin/env bash
set -euo pipefail

export TUNNEL_NAME="${TUNNEL_NAME:-deepai-mcp}"
TUNNEL_HOSTNAME="${TUNNEL_HOSTNAME:-mcp.yourdomain.com}"
LISTEN_ADDR="${LISTEN_ADDR:-127.0.0.1:8443}"

# 1. 登录 Cloudflare（浏览器中点选对应域名）
# cloudflared tunnel login

# 2. 创建命名隧道并提取 Tunnel UUID
cloudflared tunnel create "$TUNNEL_NAME"
TUNNEL_ID="$(cloudflared tunnel list -o json | python3 -c 'import json,os,sys; name=os.environ["TUNNEL_NAME"]; print(next(t["id"] for t in json.load(sys.stdin) if t["name"]==name))')"
echo "TUNNEL_ID=$TUNNEL_ID"

# 3. 自动在 Cloudflare DNS 创建 CNAME 记录
cloudflared tunnel route dns "$TUNNEL_NAME" "$TUNNEL_HOSTNAME"

# 4. 写入 ~/.cloudflared/config.yml
mkdir -p "$HOME/.cloudflared"
cat <<EOF > "$HOME/.cloudflared/config.yml"
tunnel: $TUNNEL_ID
credentials-file: $HOME/.cloudflared/$TUNNEL_ID.json

ingress:
  - hostname: $TUNNEL_HOSTNAME
    service: http://$LISTEN_ADDR
  - service: http_status:404
EOF
