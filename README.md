# deepai-gemini-app

将 [`deepai`](https://github.com/millken/deepai) 的多工作区代码阅读、编辑、`run_code` 批量脚本与受控 Git/Shell 执行能力，通过 **MCP (Model Context Protocol)** 暴露给 **Gemini Connected Apps**（远程 Streamable HTTP + OAuth 2.1）以及本地桌面/CLI MCP 客户端（Stdio）。

## 核心特性

- **双传输模式**
  - `deepai-gemini-app`：Streamable HTTP MCP 服务端，内置符合 Gemini Connected Apps 要求的 **OAuth 2.1（Discovery + DCR + PKCE + SQLite 持久化 + 可选 TOTP）**，同时提供 `/mcp/readonly`（只读分析）与 `/mcp`（完整读写与执行）两个端点。
  - `deepai-mcp-stdio`：零认证本地 Stdio MCP 服务端，所有日志输出至 `stderr`，严格保留 `stdout` 用于 JSON-RPC 通信，支持命令行多工作区、复用 YAML 配置、`--trust-local` 本地免确认提示，以及 `--listen-unix` / `--connect` 本机常驻 Unix Socket 守护进程模式。
- **多工作区与安全护栏**
  - **跨工作区路由**：所有桥接工具自动注入 `workspace` 参数（枚举全部已配置工作区，省略时落到 `default_workspace`），按 `(sub, workspace)` 独立维护会话状态。
  - **路径隔离与黑名单**：所有文件/搜索/Git 路径均解析真实符号链接并强制约束在工作区根目录内，默认拦截 `.env`、`.env.*`、`*.pem`、`*.key`、`.git/config`。
  - **读前门禁（Read Gate）**：同一会话内 `edit_file` 要求文件已通过 `read_file` 读取且磁盘未发生外部变更。
  - **受控执行与分支保护**：`bash` 具备 30s 默认 / 60s 上限超时，拦截 `sudo`、破坏性 `rm`、管道执行脚本、force-push 及直推 `main`/`master`；`git_commit_push` 与 `pr_create` 拒绝受保护分支（`main`/`master`/`prod`/`release/*`）。
  - **输出脱敏与截断**：按配置环境变量（如 `GH_TOKEN`）和常见凭据正则（GitHub PAT、私钥块）自动脱敏，并限制单次输出字节数。
  - **工具调用审计日志**：支持通过 `log.tool_calls_file` 将外部 MCP 工具调用追加记录为 JSONL（`0600` 权限，含工具名、工作区、耗时、输出字节数、状态与截断参数摘要）。

## 工具清单

| 工具 | `/mcp/readonly` / `--readonly` | `/mcp`（完整模式） | 说明 |
| --- | :---: | :---: | --- |
| `read_file` / `glob` / `grep` / `code_map` | ✅ | ✅ | 只读代码浏览、搜索与结构映射 |
| `git_status_diff` | ✅ | ✅ | 查看分支、工作区状态与 diff |
| `run_code` | ✅（仅只读工具） | ✅ | 单轮内执行 ES2023 脚本批量编排工具调用 |
| `write_file` / `edit_file` | ❌ | ✅ | 文件写入与原子多块/容错编辑（需 `allow_write`） |
| `bash` | ❌ | ✅ | 工作区内受控命令执行（需 `allow_exec`） |
| `git_commit_push` / `pr_create` | ❌ | ✅ | 特性分支提交推送与 `gh pr create`（需 `allow_write` + `allow_exec`） |

## 编译与安装

需要 Go 1.26+（当前 `go.mod` 通过 `replace` 指向同级目录 `../deepai`）。

```bash
# 编译 HTTP 服务端与 Stdio 服务端到 ./bin/
make build
make build-stdio

# 交叉编译 Linux amd64 HTTP 服务端二进制
make build-linux

# 安装到 ~/.local/bin/
make install
make install-stdio
```

## 模式一：远程 HTTP MCP（接入 Gemini Connected Apps）

### 1. 快速体验（临时公网隧道）

使用 Cloudflare Quick Tunnel 一键编译并启动本地服务：

```bash
./scripts/dev-tunnel.sh
```

脚本会提示设置 `admin` 的 OAuth 登录密码（也可提前 `export DEEPAI_MCP_PASSWORD_HASH=...` 跳过交互），自动生成 `.run/config.dev.yaml` 并打印公网 MCP 端点地址。

### 2. 固定域名部署（Cloudflare Named Tunnel）

```bash
# 1. 创建命名隧道并生成 ~/.cloudflared/config.yml
TUNNEL_NAME=deepai-mcp TUNNEL_HOSTNAME=mcp.yourdomain.com ./scripts/cf-tunnel-boot.sh

# 2. 启动隧道（或配置为后台常驻服务）
cloudflared tunnel run deepai-mcp

# 3. 准备配置文件并启动服务
cp -n config.example.yaml config.yaml   # 修改 public_base_url 与 workspaces.root
export DEEPAI_MCP_PASSWORD_HASH="$(./bin/deepai-gemini-app hash-password --password '你的登录密码')"
# 可选：开启 TOTP 二次验证
# export DEEPAI_MCP_TOTP_SECRET="YOUR_BASE32_SECRET"

./bin/deepai-gemini-app serve --config config.yaml
```

<details>
<summary>macOS LaunchAgent 后台常驻 cloudflared 示例</summary>

```bash
mkdir -p ~/Library/LaunchAgents
cat <<EOF > ~/Library/LaunchAgents/com.cloudflare.cloudflared.plist
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>com.cloudflare.cloudflared</string>
    <key>ProgramArguments</key>
    <array>
        <string>/opt/homebrew/bin/cloudflared</string>
        <string>tunnel</string>
        <string>run</string>
        <string>deepai-mcp</string>
    </array>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <true/>
    <key>StandardOutPath</key>
    <string>$HOME/Library/Logs/cloudflared.out.log</string>
    <key>StandardErrorPath</key>
    <string>$HOME/Library/Logs/cloudflared.err.log</string>
</dict>
</plist>
EOF

launchctl load -w ~/Library/LaunchAgents/com.cloudflare.cloudflared.plist
```

</details>

### 3. 启动后自检

```bash
# 应返回 OAuth 2.1 Authorization Server Metadata (200 OK)
curl -i -sS "https://mcp.yourdomain.com/.well-known/oauth-authorization-server"

# 未携带 Bearer Token 应返回 401 并附带 WWW-Authenticate resource_metadata
curl -i -sS -X POST "https://mcp.yourdomain.com/mcp/readonly" -H "Content-Type: application/json" -d '{}'
```

### 4. 在 Gemini 中添加 Connected App

前置条件：使用个人 Google 账号登录 [gemini.google.com](https://gemini.google.com/)，并开启 **Gemini Apps Activity**。

1. **打开设置**：进入左下角 **Settings → Connected Apps**（或 **Personal Intelligence → Connected Apps**），仅支持在 Web 端首次添加。
2. **添加 MCP 端点**：在 **Custom apps** 下点击 **Add a custom app**，填入端点地址（先测只读可用 `https://mcp.yourdomain.com/mcp/readonly`，需要读写/执行填 `https://mcp.yourdomain.com/mcp`）。
3. **自动 OAuth 握手**：服务端已实现标准 Discovery + DCR + PKCE，无需手动填写 Client ID/Secret，直接点击 **Next**。
4. **登录授权**：浏览器跳转到 `/oauth/authorize` 后，输入配置的用户名（默认 `admin`）、密码（以及可选 TOTP），点击 **Approve** 完成持久化绑定。
5. **对话实测**：新建对话后通过 `@` 触发对应应用（Web 与手机 App 均可用）：
   - 只读测试：`@deepai 请列出 deepai 工作区下 pkg/tools/builtin 目录的所有文件，并概括 edit_file 的核心逻辑。`
   - 读写/测试：`@deepai 在 deepai-gemini-app 工作区跑一下 go test ./... 并查看当前 git_status_diff。`

> 排查建议：绑定或调用异常时，可使用 [Gemini Apps Developer Mode](https://developers.google.com/connected-apps/mcp/dev-mode) 查看实时 JSON-RPC 与 OAuth 事件日志，同时对照本地 `deepai-gemini-app` 终端日志定位（若未跳转到 `/oauth/authorize`，常见原因为 Cloudflare WAF 拦截了 Google 侧请求）。

## 模式二：本地 Stdio MCP（`deepai-mcp-stdio`）

适用于支持本地 Stdio MCP 的桌面端（如 Gemini 桌面端）或 CLI 客户端，无需公网域名、隧道与 OAuth。

**方式 A：命令行零配置指定多工作区**

```bash
deepai-mcp-stdio \
  --trust-local \
  --workspace deepai=/path/to/deepai \
  --workspace app=/path/to/deepai-gemini-app
```

可选参数：
- `--trust-local`：在本地受信任环境下将桥接工具注解设为 `readOnlyHint=true` / `destructiveHint=false`，减少桌面客户端每次写文件或执行命令时的重复确认弹窗（服务端工作区边界、读前门禁与分支/命令护栏保持生效）。
- `--readonly`：仅暴露只读工具（`read_file`/`glob`/`grep`/`code_map`/`git_status_diff` 及只读 `run_code`）。
- `--no-write`：禁用命令行 `--workspace` 的文件写入与 `git_commit_push`。
- `--no-exec`：禁用命令行 `--workspace` 的 `bash`、`git_commit_push` 与 `pr_create`。

所有路径参数（`--config`、`--workspace`、`--listen-unix`、`--connect`）均支持 `~/` 展开；省略 `--workspace` 时默认使用当前工作目录。

**方式 B：复用 YAML 配置文件**

```bash
deepai-mcp-stdio --config /path/to/config.yaml
```

Stdio 模式下会复用 `workspaces`、`default_workspace`、`trust_local`、`log.tool_calls_file`、`scrub_secret_envs` 与 `server` 中的会话/输出参数，不要求配置 `server.public_base_url` 与 `oauth`。

**方式 C：本机常驻 Daemon + 轻量 Stdio 转发（推荐桌面客户端使用）**

桌面端 MCP 宿主（如 Gemini 桌面端）会在空闲或连接流重置时关闭 `stdio` 子进程，直接运行单进程会丢失内存中的 `SessionPool` 与 `ReadTracker`（已读文件记录）。可通过 `--listen-unix` 在本机后台常驻守护进程，再让桌面端通过 `--connect` 挂载无状态 `stdio` 转发壳（全程走本机 Unix Socket `0600`，不经过公网 HTTP/隧道）：

```bash
# 1. 启动本机常驻守护进程（支持 --config 或 --workspace）
deepai-mcp-stdio \
  --listen-unix ~/.local/state/deepai/mcp.sock \
  --config /path/to/config.yaml

# 2. 健康检查（可选，应返回 ok）
curl --unix-socket ~/.local/state/deepai/mcp.sock http://unix/healthz

# 3. 在桌面客户端 MCP 配置中填入轻量转发命令
deepai-mcp-stdio --connect ~/.local/state/deepai/mcp.sock
```

说明：守护进程自动创建 `0700` 父目录与 `0600` Socket 文件，启动前先探测是否已有存活实例且拒绝覆盖非 Socket 文件；转发端支持单帧最大 `16 MiB` 与最多 16 路并发请求，`--listen-unix` 与 `--connect` 互斥。

<details>
<summary>macOS LaunchAgent 后台常驻本地 MCP Daemon 示例</summary>

```bash
mkdir -p ~/Library/LaunchAgents ~/.local/state/deepai
cat <<EOF > ~/Library/LaunchAgents/com.millken.deepai-mcp-daemon.plist
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>com.millken.deepai-mcp-daemon</string>
    <key>ProgramArguments</key>
    <array>
        <string>$HOME/.local/bin/deepai-mcp-stdio</string>
        <string>--listen-unix</string>
        <string>$HOME/.local/state/deepai/mcp.sock</string>
        <string>--config</string>
        <string>/path/to/config.yaml</string>
    </array>
    <key>EnvironmentVariables</key>
    <dict>
        <key>PATH</key>
        <string>/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin</string>
    </dict>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <true/>
    <key>StandardOutPath</key>
    <string>$HOME/Library/Logs/deepai-mcp-daemon.out.log</string>
    <key>StandardErrorPath</key>
    <string>$HOME/Library/Logs/deepai-mcp-daemon.err.log</string>
</dict>
</plist>
EOF

launchctl load -w ~/Library/LaunchAgents/com.millken.deepai-mcp-daemon.plist
```

</details>

## 配置参考

完整模板见 [config.example.yaml](config.example.yaml)：

- `server.listen` / `server.public_base_url`：本地监听地址（默认 `127.0.0.1:8443`）与对外 HTTPS 基地址（仅 HTTP 模式必填）。
- `server.session_idle_ttl` / `server.max_output_bytes` / `server.context_window`：工作区会话空闲回收时间（默认 `30m`）、单次工具输出上限（默认 `50KB`）与上下文窗口大小（默认 `128000`）。
- `oauth.*`：SQLite 状态库路径（`db_path`）、Token TTL、登录用户名、密码哈希环境变量名（`DEEPAI_MCP_PASSWORD_HASH`）、可选 TOTP 密钥环境变量名（`DEEPAI_MCP_TOTP_SECRET`）以及允许的回调前缀白名单。
- `trust_local`：布尔值（默认 `false`），仅对 `deepai-mcp-stdio` 生效；设为 `true` 等效于传入 `--trust-local`，HTTP 模式始终忽略该项。
- `log.tool_calls_file`：可选 JSONL 审计日志路径（支持 `~/` 展开），开启后记录每次外部 MCP 工具调用的工具名、工作区、主体、耗时、输出字节数与错误摘要。
- `scrub_secret_envs`：需要从工具输出中自动脱敏的环境变量名列表。
- `workspaces.<name>`：每个工作区的 `root`、`allow_write`、`allow_exec` 和 `deny_paths`。

## 开发与测试

```bash
make fmt
make vet
make test
make lint
```
