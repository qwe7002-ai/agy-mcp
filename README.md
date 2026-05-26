# agy-mcp

MCP server that exposes the [Antigravity CLI](https://antigravity.google) (`agy.exe`)
as four tools — `query`, `code_review`, `analyze_code`, and `update_docs` — so
Claude Code (or any other MCP client) can delegate work to agy over stdio.

## Why

`agy.exe` refuses to run when its stdio is redirected — it checks
`IsInputRedirected / IsOutputRedirected / IsErrorRedirected` at startup and exits 0
silently if any of them are pipes. That makes it unusable from a Claude tool session
unless wrapped.

This server bypasses the problem by **spawning agy inside a fresh, hidden console**
and **reading the rendered screen buffer back** when it finishes. Concretely, every
tool call:

1. Writes a one-shot PowerShell script that resizes the new console's buffer to
   500x32000, clears it, runs `agy.exe -p <prompt> --print-timeout <t>`, then
   dumps the rendered buffer via `$Host.UI.RawUI.GetBufferContents`.
2. Writes a one-line VBScript launcher and runs it with `wscript.exe //B`. The
   VBScript calls `WScript.Shell.Run("<pwsh> ... -File <script>", 0, True)`:
   `wscript` owns no console, so pwsh gets a brand-new console (agy sees real,
   non-redirected handles); **window style `0` keeps that console hidden, so no
   window flashes on screen**; and `True` blocks until pwsh exits (Go in turn
   waits on `wscript`'s handle). `//B` suppresses the modal Windows Script Host
   error dialog so a failure can't hang invisibly.
3. Reads the output file and returns it as MCP text content.

An earlier iteration shelled out to a separate PowerShell wrapper
(`C:\Users\qwe7002\.local\bin\agyp.ps1`) that captured output via
`Start-Transcript`. That dropped large chunks of long responses — Start-Transcript
doesn't reliably observe native-EXE writes that go directly to the console handle.
Reading the rendered buffer instead gets the final pixels-on-glass state, which
matches what a human watching the window would see.

## Tools

### `query`

Send any prompt to agy. Use for:
- "what's the latest version of X" / "does Y exist in API Z"
- Web/version verification
- A second-opinion answer when Claude is uncertain

Arguments:
- `prompt` (string, required): full prompt. Embed absolute file paths in the body
  when you want agy to read source — agy can read any filesystem path without an
  explicit allowlist.
- `timeout` (string, default `"5m"`): agy's `--print-timeout`.

### `code_review`

Have agy review a change for bugs, race conditions, deadlocks, security issues.

Arguments:
- `paths` (array of string, required): absolute paths of source files / directory
  roots agy should read. Always provide these so agy sees the full context, not
  just the diff hunks.
- `diff` (string, optional): raw diff text, OR an absolute path to a `.diff` /
  `.patch` / `.txt` file. If a path is given, the prompt references it instead of
  inlining the content.
- `context` (string, optional): one- or two-sentence summary of what changed and
  why.
- `concerns` (string, optional): specific things to focus on.
- `timeout` (string, default `"10m"`): agy's `--print-timeout`. Reviews need more
  time than queries.

agy is told "Output only your review as plain text. Do NOT edit, write, or create
any file." so it stays read-only.

### `analyze_code`

Have agy **read a project's source and explain how it is implemented** — overall
architecture, key modules and their responsibilities, important data
structures/algorithms, control and data flow, and notable patterns. Point it at a
local folder or a remote git repo.

Arguments (provide exactly one of `path` / `git_url`):
- `path` (string): absolute path to a local project folder to analyze.
- `git_url` (string): git repository URL. The repo is **shallow-cloned**
  (`git clone --depth 1`) into a temp dir under `AGY_MCP_TMP` and **deleted after
  the call**.
- `branch` (string, optional): for `git_url` only — branch or tag to check out
  (passed to `git clone --branch`). Defaults to the repo's default branch.
- `focus` (string, optional): a specific implementation question or feature to
  target (e.g. `"how is the retry/backoff logic implemented"`). When omitted, agy
  produces a full architecture overview.
- `timeout` (string, default `"10m"`): agy's `--print-timeout`.

agy runs read-only — it is told "Output only your analysis as plain text. Do NOT
edit, write, or create any file." — and is invoked with `--add-dir <root>` so the
project is its workspace root. Returns agy's analysis text.

### `update_docs`

Have agy **update documentation in place** to reflect the code changes since the
last release. The server gathers the git history itself (commit log + diff for
`<last tag>..HEAD` by default), hands that to agy along with the doc paths, and
runs agy with write access so it edits the files directly.

Unlike `query` / `code_review`, this tool lets agy **write files**: it invokes agy
with `--dangerously-skip-permissions` and `--add-dir <repo>` (plus each doc's
directory), so agy can read the repo and edit the listed docs without prompting.

Arguments:
- `repo` (string, required): absolute path to the git repository root.
- `doc_paths` (array of string, required): doc files agy should create or update.
  Absolute, or relative to `repo` (e.g. `"README.md"`, `"docs/CHANGELOG.md"`). A
  file that doesn't exist yet is created.
- `since` (string, optional): git ref (tag/commit/branch) to treat as the last
  release. Defaults to the most recent tag via `git describe --tags --abbrev=0`;
  if the repo has no tags, the full history is summarized.
- `instructions` (string, optional): guidance — which sections to focus on, style
  / format rules, target audience, etc.
- `timeout` (string, default `"10m"`): agy's `--print-timeout`.

The diff handed to agy is capped (50 KB); past that, agy gets the `--stat` file
list plus a note and reads the repo files for current content. Returns agy's
summary of what it changed.

> **Note:** this tool modifies files in the target repo. Run it on a clean working
> tree (or a branch) so you can review agy's edits with `git diff` afterward.

## Build

```pwsh
cd c:\Users\qwe7002\project\agy-mcp
go build -o agy-mcp.exe .
```

Produces a single ~8.4 MB binary. The only runtime dependency is `pwsh` (PowerShell
7) on PATH and `agy.exe` at the default install location (overridable via env).

## Register with Claude Code

Add the following to the `mcpServers` block in `C:\Users\qwe7002\.claude.json`:

```json
"agy": {
  "type": "stdio",
  "command": "C:\\Users\\qwe7002\\project\\agy-mcp\\agy-mcp.exe",
  "args": [],
  "env": {}
}
```

Or copy the binary to `C:\Users\qwe7002\.local\bin\agy-mcp.exe` alongside
`notebooklm-mcp.exe` and update the command path accordingly.

Restart Claude Code; the tools surface as `mcp__agy__query`,
`mcp__agy__code_review`, `mcp__agy__analyze_code`, and `mcp__agy__update_docs`.

## Configuration

Environment variables (all optional):

| Var | Default | Purpose |
| --- | --- | --- |
| `AGY_MCP_AGY_EXE` | `C:\Users\qwe7002\AppData\Local\agy\bin\agy.exe` | Path to `agy.exe` |
| `AGY_MCP_PWSH` | `pwsh` | PowerShell 7 executable (full path also OK) |
| `AGY_MCP_TMP` | `%TEMP%` | Where prompt / output / inner-script temp files are written |
| `AGY_MCP_LOG_DIR` | `C:\Users\qwe7002\project\agy-mcp\logs` | Server log directory |

## Logs

One log file per startup-date under `logs/agy-mcp-YYYY-MM-DD.log`. Records every
tool invocation with timeout, prompt length, and response length. Errors include
the wrapper's stdout + stderr for debugging.

## Smoke test

```pwsh
$req = @"
{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"smoke","version":"0.0"}}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"query","arguments":{"prompt":"Reply with exactly AGY-MCP-SMOKE-OK and nothing else.","timeout":"3m"}}}
"@
$req | .\agy-mcp.exe
```

A working install returns a JSON-RPC result whose content is exactly
`AGY-MCP-SMOKE-OK`. agy runs in a hidden console, so no window appears.

## Known limits

- **No prompt allowlist.** The MCP forwards anything the caller sends to agy.
  Treat it as you'd treat agy itself.
- **Buffer ceiling.** The new console is 500 columns by 32000 rows. Responses
  that exceed that capacity will lose lines off the top. In practice this is
  enough for any code review or query you'd reasonably issue.
- **Trailing whitespace stripped.** The buffer rows are padded with spaces; the
  capture path runs `.TrimEnd()` per row to strip the padding, which also
  strips intentional trailing whitespace inside the response.
- **Context cancel grace.** Cancelling a tool call kills only the outer
  `wscript.exe` we launched. The detached hidden console + `pwsh` + `agy.exe`
  keep running until agy's own `--print-timeout` fires; they don't free their
  slot immediately, and a late `pwsh` may re-create its output temp file after
  cleanup has run.
- **`analyze_code` clone leak on cancel.** When `analyze_code` clones a
  `git_url`, the clone is deleted on return. But if the call is cancelled while
  agy is still reading the clone, agy (detached, per the caveat above) holds
  open handles, so `os.RemoveAll` fails and the clone dir lingers under
  `AGY_MCP_TMP` (`agy-mcp-clone-*`). The failure is logged, not fatal. On the
  next server startup a background sweep reclaims any leftover `agy-mcp-clone-*`
  dirs older than 30 minutes (locked ones are skipped), so leaks self-heal across
  restarts.
