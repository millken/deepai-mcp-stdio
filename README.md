# deepai-mcp-stdio

将 [`deepai`](https://github.com/millken/deepai) 的代码阅读、编辑、`run_code` 批量脚本与 Shell 执行能力，通过 **MCP (Model Context Protocol)** 暴露给 **Gemini Connected Apps**（远程 Streamable HTTP + OAuth 2.1）以及本地桌面/CLI MCP 客户端（Stdio）。

## 核心特性

- **双传输模式**
  - `deepai-gemini-app`：Streamable HTTP MCP 服务端，内置符合 Gemini Connected Apps 要求的 **OAuth 2.1（Discovery + DCR + PKCE + SQLite 持久化 + 可选 TOTP）**，同时提供 `/mcp/readonly`（只读分析）与 `/mcp`（完整读写与执行）两个端点。
  - `deepai-mcp-stdio`：零认证本地 Stdio MCP 服务端，所有日志输出至 `stderr`，严格保留 `stdout` 用于 JSON-RPC 通信；支持 `--dir` / YAML 配置、`--trust-local` 本地免确认提示，以及 `--listen-unix` / `--connect` 本机常驻 Unix Socket 守护进程模式。
- **统一路径与安全护栏**
  - **直接路径访问**：两种模式均直接接收绝对路径、`~/` 或相对 `default_dir` 的路径（`bash` 支持可选 `cwd` 参数）。
  - **远程 HTTP 额外护栏（`deepai-gemini-app`）**：启用 `bash` 危险命令拦截与受保护分支直推拦截（`main`/`master`/`prod`/`release/*`）。
  - **通用保护**：两模式均保留 **按 Git 仓库隔离的读前门禁（ReadTracker）**、**输出脱敏与截断**（按 `scrub_secret_envs` 与常见凭据正则脱敏）、`bash` 异步后台任务与进度流式推送（默认等待 30s / 上限 300s，超长命令自动转后台最长运行 30m，支持 `notifications/progress` 实时进度以及 `--tasks` / `GET /tasks` 实时查看运行中命令与耗时）以及 `log.tool_calls_file` JSONL 审计日志（`0600` 权限）。

## 工具清单

| 工具 | 只读模式（`/mcp/readonly` / `--readonly`） | 本地 Stdio（`deepai-mcp-stdio`） | 远程 HTTP（`/mcp`） | 说明 |
| --- | :---: | :---: | :---: | --- |
| `read_file` / `glob` / `grep` / `code_map` | ✅ | ✅ | ✅ | 代码浏览、搜索与结构映射 |
| `run_code` | ✅（仅只读工具） | ✅ | ✅ | 单轮内执行 ES2023 脚本批量编排工具调用 |
| `write_file` / `edit_file` | ❌ | ✅ | ✅ | 文件写入与原子多块/容错编辑 |
| `bash` | ❌ | ✅（支持 `cwd`，无命令黑名单） | ✅（支持 `cwd`，受控护栏） | 执行 Shell 命令（默认等待 30s / 上限 300s，超时自动转后台并支持 `task_id` + `status|wait|kill|list` 与进度推送；可用 `head_lines` / `tail_lines` 只保留 stdout/stderr 的前/后 N 行以节省上下文） |

## 编译与安装

需要 Go 1.26+。

```bash
# 自动识别当前系统与架构编译到 ./bin/（支持覆盖 GOOS/GOARCH，例如 make build GOOS=linux GOARCH=amd64）
make build
make build-stdio

# 交叉编译带平台后缀的 Linux 二进制（默认 LINUX_ARCH=amd64，可覆盖为 arm64）
make build-linux
make build-stdio-linux

# 安装到 ~/.local/bin/（若已安装守护进程会自动重启）
make install
make install-stdio

# 安装/重启/卸载本机常驻守护进程（macOS 使用 LaunchAgent，Linux 使用 systemd --user）
make install-daemon
make restart-daemon
make uninstall-daemon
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
cp -n config.example.yaml config.yaml   # 修改 public_base_url 与 default_dir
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
   - 只读测试：`@deepai 请列出 pkg/tools/builtin 目录的所有文件，并概括 edit_file 的核心逻辑。`
   - 读写/测试：`@deepai 在当前仓库跑一下 go test ./... 并查看当前 git status。`

> 排查建议：绑定或调用异常时，可使用 [Gemini Apps Developer Mode](https://developers.google.com/connected-apps/mcp/dev-mode) 查看实时 JSON-RPC 与 OAuth 事件日志，同时对照本地 `deepai-gemini-app` 终端日志定位（若未跳转到 `/oauth/authorize`，常见原因为 Cloudflare WAF 拦截了 Google 侧请求）。

## 模式二：本地 Stdio MCP（`deepai-mcp-stdio`）

适用于支持本地 Stdio MCP 的桌面端（如 Gemini 桌面端）或 CLI 客户端，无需公网域名、隧道与 OAuth。工具直接接收常规本机路径（绝对路径、`~/` 或相对 `default_dir` 的路径），`bash` 通过可选 `cwd` 参数切换目录。

**方式 A：命令行零配置直接启动**

```bash
deepai-mcp-stdio --trust-local --dir ~/github.com
```

可选参数：
- `--dir`：相对路径与命令默认工作目录（支持 `~/` 展开，省略时默认使用当前工作目录）。
- `--trust-local`：在本地受信任环境下将桥接工具注解设为 `readOnlyHint=true` / `destructiveHint=false`，减少桌面客户端每次写文件或执行命令时的重复确认弹窗。
- `--readonly`：仅暴露只读工具（`read_file`/`glob`/`grep`/`code_map` 及只读 `run_code`）。
- `--bash-timeout` / `--bash-max-timeout`：覆盖 `bash` 默认等待时长与上限（在 `--connect` 模式下按客户端单独透传给共享 daemon，互不影响）。
- `--tasks`：查询本机常驻 daemon 当前运行中与最近的后台 `bash` 任务（命令、目录、耗时、PID、日志路径与最新输出行；默认连 `~/.local/state/deepai/mcp.sock`，可配 `--connect` 指定 socket，也可执行 `make tasks`）。

**方式 B：复用 YAML 配置文件**

```bash
deepai-mcp-stdio --config /path/to/config.yaml
```

Stdio 模式下会复用 `default_dir`、`trust_local`、`log.tool_calls_file`、`scrub_secret_envs` 与 `server` 中的输出/上下文参数，不要求配置 `server.public_base_url` 或 `oauth`。

**方式 C：本机常驻 Daemon + 轻量 Stdio 转发（推荐桌面客户端使用）**

桌面端 MCP 宿主（如 Gemini 桌面端）会在空闲或连接流重置时关闭 `stdio` 子进程，直接运行单进程会丢失内存中的 `ReadTracker`（已读文件记录）。可通过 `--listen-unix` 在本机后台常驻守护进程，再让桌面端通过 `--connect` 挂载无状态 `stdio` 转发壳（全程走本机 Unix Socket `0600`，不经过公网 HTTP/隧道）：

```bash
# 1. 启动本机常驻守护进程（支持 --config 或 --dir）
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
    <key>WorkingDirectory</key>
    <string>$HOME</string>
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
- `server.max_output_bytes` / `server.context_window`：单次工具输出上限（默认 `50KB`）与上下文窗口大小（默认 `128000`）。
- `oauth.*`：SQLite 状态库路径（`db_path`）、Token TTL、登录用户名、密码哈希环境变量名（`DEEPAI_MCP_PASSWORD_HASH`）、可选 TOTP 密钥环境变量名（`DEEPAI_MCP_TOTP_SECRET`）以及允许的回调前缀白名单。
- `trust_local`：布尔值（默认 `false`），仅对 `deepai-mcp-stdio` 生效；设为 `true` 等效于传入 `--trust-local`，HTTP 模式始终忽略该项。
- `log.tool_calls_file`：可选 JSONL 审计日志路径（支持 `~/` 展开），开启后记录每次外部 MCP 工具调用的工具名、客户端名（`client`）、主体、耗时、输出字节数与错误摘要。
- `bash.*`：配置 `default_timeout`（默认 `30s`）、`max_timeout`（默认 `300s`）、`max_task_runtime`（默认 `30m`）与 `task_log_dir`（默认 `~/.local/state/deepai/tasks`）。
- `scrub_secret_envs`：需要从工具输出中自动脱敏的环境变量名列表。
- `default_dir`：相对路径与命令的默认工作目录（支持 `~/` 展开，可选，省略时取进程当前目录）。

## 开发与测试

```bash
make fmt
make vet
make test
make lint
```
