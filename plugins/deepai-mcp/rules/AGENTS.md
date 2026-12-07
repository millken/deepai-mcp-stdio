# Prefer DeepAI Local MCP Tools

When working with local codebases, files, or shell commands, prefer the `deepai-mcp_local` MCP server tools (via `call_mcp_tool` with `ServerName: "deepai-mcp_local"`) over built-in file and terminal tools whenever they cover the operation:

- **Batched operations (`run_code` — key rule)**: Always use `run_code` (e.g., with `Promise.all`) whenever reading **2 or more files (`2+` files)**, or when chaining/fanning out multiple `glob`, `grep`, `read_file`, `edit_file`, or `bash` calls in a single turn instead of issuing many separate tool calls. For uncertain or guessed file paths, confirm with `tools.glob` first or use `Promise.allSettled` / `.catch(...)` so a single missing file does not abort the whole batch.
- **Codebase exploration**: Use `code_map` first when exploring an unfamiliar repository or sizing up files (`depth=tree`, `depth=symbols`, `depth=api`, or `include_content=true` for a subtree).
- **File search & reading**: Use `glob`, `grep`, and `read_file` (supports `start_line`/`end_line` and structural outlines for large files; for `2+` files, batch them in `run_code`).
- **Editing & writing**: Use `edit_file` (always read the file with `deepai-mcp_local`'s `read_file` first to satisfy ReadTracker) and `write_file`.
- **Shell commands**: Use `bash` for local shell commands; long-running builds/tests automatically promote to background tasks with `task_id` + `log_path` and can be managed via `bash` with `task_id` and `action: "wait" | "status" | "kill" | "list"` (plus optional `offset` for incremental log reads). For builds/test suites expected to take >15s (or under clients with short tool timeouts), prefer `background: true` (or a shorter `timeout`, e.g. `15`) and poll/wait via `task_id` instead of manual `&` / `pgrep` / `sleep` shell loops.

Fall back to Antigravity's built-in tools for capabilities `deepai-mcp_local` does not cover (such as Antigravity artifacts, image/PDF/audio/video reading, browser automation, subagents, or web search).
