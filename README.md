# Soulshack User Guide

![soulshack](docs/images/logo.png)

**Soulshack** is an advanced IRC chatbot powered by LLMs, designed to bridge traditional chat with modern AI capabilities.

## Features

-   **Multi-Provider Support**: Works with OpenAI, Anthropic, Google Gemini, DeepSeek, OpenRouter, Hugging Face, and Ollama.
-   **Unified Tool System**: Supports shell scripts, MCP servers, built-in filesystem/shell tools, and native IRC tools.
-   **Hardened by Default**: Platform sandboxing enabled by default, fail-closed admin controls, startup environment secret scrubbing, and full TLS + SASL support.
-   **Conversation Management**: Per-channel and per-PM memory with configurable context budgets, idle expiry, and optional SQLite persistence.
-   **Streaming & Resilience**: Real-time IRC-chunked responses, panic recovery, graceful shutdown draining, and exponential-backoff reconnection.
-   **YAML Agents & Subagents**: Event-driven YAML agents (URL, op, topic, and command triggers) and background child agents.
-   **Runtime Configuration**: Manage settings, admins, and tools live via IRC commands.

## Quickstart

### Option 1: Docker

```bash
docker build . -t soulshack:dev
```

> **Note**: `--sandbox` is enabled by default (`bubblewrap` is installed in the image). Inside unprivileged containers where user namespaces are restricted, either grant the required container capabilities or pass `--sandbox=false` to rely on container isolation.

### Option 2: Build from Source

**Prerequisites**: Go 1.27+

1.  **Clone and Build**:
    ```bash
    git clone https://github.com/pkdindustries/soulshack.git
    cd soulshack
    go build -o soulshack ./cmd/soulshack
    # Optional: inject a release version at build time
    go build -ldflags "-X pkdindustries/soulshack/internal/bot.Version=1.0.0" -o soulshack ./cmd/soulshack
    ```

2.  **Run**:

    #### Configuration File (Recommended)

    **Local Binary**:
    ```bash
    ./soulshack --config examples/chatbot.yml
    ```

    **Docker**:
    ```bash
    # Mount config file to container
    docker run -v $(pwd)/examples/chatbot.yml:/config.yml soulshack:dev \
      --config /config.yml
    ```

    #### All Flags (Kitchen Sink)

    **Local Binary**:
    ```bash
    ./soulshack \
      --nick soulshack \
      --server irc.example.com \
      --port 6697 \
      --tls \
      --channel '#soulshack' \
      --saslnick mybot \
      --saslpass mypassword \
      --admins "admin!~admin@trusted.host" \
      --model openai/gpt-5.1 \
      --openaikey "sk-..." \
      --maxtokens 4096 \
      --temperature 1 \
      --apitimeout 5m \
      --tool "examples/tools/datetime.sh" \
      --tool "irc__op" \
      --effort off \
      --verbose
    ```

    **Docker**:
    ```bash
    docker run soulshack:dev \
      --nick soulshack \
      --server irc.example.com \
      --port 6697 \
      --tls \
      --channel '#soulshack' \
      --saslnick mybot \
      --saslpass mypassword \
      --admins "admin!~admin@trusted.host" \
      --model openai/gpt-5.1 \
      --openaikey "sk-..." \
      --maxtokens 4096 \
      --temperature 1 \
      --apitimeout 5m \
      --effort off \
      --verbose
    # Note: Local file tools/scripts require volume mounts to work in Docker
    ```

    #### Ollama (Local)

    **Local Binary**:
    ```bash
    ./soulshack \
      --server irc.example.com \
      --channel '#soulshack' \
      --model ollama/qwen3:30b \
      --ollamaurl "http://localhost:11434"
    ```

    **Docker**:
    ```bash
    # Use --network host to access Ollama on localhost
    docker run --network host soulshack:dev \
      --server irc.example.com \
      --channel '#soulshack' \
      --model ollama/qwen3:30b \
      --ollamaurl "http://localhost:11434"
    ```

    #### Anthropic

    **Local Binary**:
    ```bash
    ./soulshack \
      --server irc.example.com \
      --channel '#soulshack' \
      --model anthropic/claude-opus-4.5 \
      --anthropickey "sk-ant-..."
    ```

    **Docker**:
    ```bash
    docker run soulshack:dev \
      --server irc.example.com \
      --channel '#soulshack' \
      --model anthropic/claude-opus-4.5 \
      --anthropickey "sk-ant-..."
    ```

## Configuration

Configuration precedence is strictly: **CLI flags > `SOULSHACK_*` environment variables > YAML config file > defaults**.

-   Every flag can be set via its corresponding `SOULSHACK_<FLAG>` environment variable (for example, `SOULSHACK_SERVER`, `SOULSHACK_OPENAIKEY`, `SOULSHACK_SANDBOX`, `SOULSHACK_CONFIG`).
-   Empty `SOULSHACK_*` environment variables are treated as unset and will not override YAML values or flip true-by-default boolean flags.
-   Running with no CLI flags still starts normally when any non-empty `SOULSHACK_*` environment variable is set (for example, in Docker).

### Configuration Flags

| Flag | Default | Env Variable | Description |
|------|---------|--------------|-------------|
| `-b, --config` | | `SOULSHACK_CONFIG` | Path to YAML config file |
| `-n, --nick` | `soulshack` | `SOULSHACK_NICK` | Bot nickname |
| `-s, --server` | `localhost` | `SOULSHACK_SERVER` | IRC server address |
| `-p, --port` | `6667` | `SOULSHACK_PORT` | IRC server port (1–65535) |
| `-c, --channel` | | `SOULSHACK_CHANNEL` | Channel to join |
| `--channelkey` | | `SOULSHACK_CHANNELKEY` | Channel key (password) for joining |
| `-e, --tls` | `false` | `SOULSHACK_TLS` | Enable TLS for the IRC connection |
| `--tlsinsecure` | `false` | `SOULSHACK_TLSINSECURE` | Skip TLS certificate verification |
| `--saslnick` | | `SOULSHACK_SASLNICK` | SASL username |
| `--saslpass` | | `SOULSHACK_SASLPASS` | SASL password |
| `-A, --admins` | *(empty — fail closed)* | `SOULSHACK_ADMINS` | Comma-separated admin hostmasks (`nick!user@host`, case-insensitive, `*` and `?` wildcards) |
| `-V, --verbose` | `false` | `SOULSHACK_VERBOSE` | Enable debug logging (shortcut for `--loglevel=debug`) |
| `--loglevel` | `info` | `SOULSHACK_LOGLEVEL` | Log level: `debug`, `info`, `warn`, `error` |
| `--logformat` | `text` | `SOULSHACK_LOGFORMAT` | Log format: `text` (colorized) or `json` |
| `-a, --addressed` | `true` | `SOULSHACK_ADDRESSED` | Require bot to be addressed by nick in channels |
| `--prompt` | `"you are a helpful chatbot. do not use caps. do not use emoji."` | `SOULSHACK_PROMPT` | Initial system prompt |
| `--greeting` | `"hello."` | `SOULSHACK_GREETING` | Prompt used when the bot joins the channel (empty disables greeting) |
| `--model` | `ollama/llama3.2` | `SOULSHACK_MODEL` | LLM model (`provider/name`) |
| `--maxtokens` | `default` | `SOULSHACK_MAXTOKENS` | Max tokens per response (`off`/`default`/`0` = provider default) |
| `--temperature` | `0.7` | `SOULSHACK_TEMPERATURE` | Sampling temperature (0–2) |
| `--topp` | `default` | `SOULSHACK_TOPP` | Nucleus sampling `top_p`, 0–1 (`off`/`default`/`0` = provider default; compat alias: `--top_p` / `SOULSHACK_TOP_P`) |
| `--topk` | `default` | `SOULSHACK_TOPK` | Sample from the `k` likeliest tokens (`off`/`default`/`0` = provider default) |
| `--minp` | `default` | `SOULSHACK_MINP` | Min-p sampling floor, 0–1 (`off`/`default`/`0` = provider default) |
| `--presencepenalty` | `default` | `SOULSHACK_PRESENCEPENALTY` | Presence penalty, -2 to 2 (`off`/`default`/`0` = provider default) |
| `--effort` | `off` | `SOULSHACK_EFFORT` | Reasoning effort: `off`, `dynamic`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`, or a token budget (compat alias: `--thinkingeffort` / `SOULSHACK_THINKINGEFFORT`) |
| `--stream` | `true` | `SOULSHACK_STREAM` | Enable streaming responses |
| `-t, --apitimeout` | `5m` | `SOULSHACK_APITIMEOUT` | Timeout for each completion request |
| `--openaikey` | | `SOULSHACK_OPENAIKEY` | OpenAI API key |
| `--openaiurl` | | `SOULSHACK_OPENAIURL` | Custom OpenAI-compatible API endpoint (`openai/` models only) |
| `--anthropickey` | | `SOULSHACK_ANTHROPICKEY` | Anthropic API key |
| `--geminikey` | | `SOULSHACK_GEMINIKEY` | Google Gemini API key |
| `--ollamaurl` | `http://localhost:11434` | `SOULSHACK_OLLAMAURL` | Ollama API endpoint |
| `--ollamakey` | | `SOULSHACK_OLLAMAKEY` | Ollama API key (Bearer token) |
| `--deepseekkey` | | `SOULSHACK_DEEPSEEKKEY` | DeepSeek API key |
| `--openrouterkey` | | `SOULSHACK_OPENROUTERKEY` | OpenRouter API key |
| `--huggingfacekey` | | `SOULSHACK_HUGGINGFACEKEY` | Hugging Face API key |
| `--tool` | | `SOULSHACK_TOOL` | Tool spec to load: shell script, MCP JSON, or built-in/IRC tool name (repeatable) |
| `--sandbox` | `true` | `SOULSHACK_SANDBOX` | Sandbox shell, `bash`, and MCP tools (macOS `sandbox-exec`, Linux `bwrap`) |
| `--showthinkingaction` | `true` | `SOULSHACK_SHOWTHINKINGACTION` | Send IRC action when reasoning takes over 30s |
| `--showtoolactions` | `true` | `SOULSHACK_SHOWTOOLACTIONS` | Send `[calling toolname]` IRC actions while running tools |
| `--tooldir` | none | `SOULSHACK_TOOLDIR` | Directories `/tools add` may load new tool scripts or MCP configs from (YAML: `tooldir`) |
| `--maxcontext` | `100000` | `SOULSHACK_MAXCONTEXT` | Per-request token budget; history is compacted to fit (auto-clamped to smaller model windows; must be positive) |
| `-S, --sessionduration` | `off` | `SOULSHACK_SESSIONDURATION` | Idle time before a conversation is forgotten (`off`/`0` = never) |
| `--sessiondb` | | `SOULSHACK_SESSIONDB` | SQLite file for persistent conversations (empty = in-memory) |
| `-m, --chunkmax` | `350` | `SOULSHACK_CHUNKMAX` | Max characters per IRC message chunk (`0` = default, or >= 4) |
| `--subagents` | `false` | `SOULSHACK_SUBAGENTS` | Offer background child agents via `spawn_agent` |
| `--subagentmodel` | | `SOULSHACK_SUBAGENTMODEL` | Child agent model (empty inherits bot model) |
| `--subagenttimeout` | `15m` | `SOULSHACK_SUBAGENTTIMEOUT` | Child agent execution time limit |
| `--subagentmax` | `4` | `SOULSHACK_SUBAGENTMAX` | Max concurrent child agents globally (`0` = unlimited) |
| `--subagentmaxperchat` | `2` | `SOULSHACK_SUBAGENTMAXPERCHAT` | Max concurrent child agents per conversation (`0` = unlimited) |

Join greetings (`--greeting`) run unprivileged with zero tools enabled (`CompleteWithoutTools`). For URL watching, op watching, topic triggers, or custom `!command` handlers, define event-driven agents under YAML `agents:` (see [Subagents & Configured Agents](#subagents--configured-agents)).

### YAML Configuration

Soulshack strictly validates YAML configuration files: **unknown keys, duplicate settings, multi-document streams, and invalid values are rejected at startup** (no keys are silently ignored).

Both **nested** and **flat** YAML formats are supported (you can use either style, provided no setting is specified twice). List settings (`admins`, `tool`/`tools`, `tooldir`/`tooldirs`, and agent `tools`, `channels`, and `from`) accept either a YAML sequence or a comma-separated scalar; use YAML sequence syntax when an entry contains a literal comma.

#### Nested YAML Format

```yaml
server:
  nick: "soulshack"
  server: "irc.example.com"
  port: 6697
  channel: "#soulshack"
  channelkey: ""
  tls: true              # alias: ssl
  tlsinsecure: false
  saslnick: "soulshack"
  saslpass: "your-password"

bot:
  admins:
    - "admin!~admin@trusted.host"
  addressed: true
  prompt: "you are a helpful chatbot."
  greeting: "hello."
  sandbox: true
  loglevel: "info"
  logformat: "text"
  tools:                 # alias: tool
    - "examples/tools/datetime.sh"
    - "irc__op"
  showthinkingaction: true
  showtoolactions: true
  subagents: false
  subagentmodel: ""
  subagenttimeout: "15m"
  subagentmax: 4
  subagentmaxperchat: 2

model:
  model: "openai/gpt-5.1"
  maxtokens: default
  temperature: 0.7
  topp: default          # alias: top_p (off/default/0 = provider default, 0-1)
  topk: default          # alias: top_k (off/default/0 = provider default, >= 0)
  minp: default          # alias: min_p (off/default/0 = provider default, 0-1)
  presencepenalty: default # alias: presence_penalty (off/default/0 = provider default, -2 to 2)
  effort: "off"          # alias: thinkingeffort, thinking_effort
  stream: true

session:
  chunkmax: 350
  maxcontext: 100000
  sessionduration: "30m" # alias: ttl
  sessiondb: ""          # alias: path

api:
  apitimeout: "5m"       # alias: timeout
  ollamaurl: "http://localhost:11434"
  # Prefer SOULSHACK_* environment variables for API keys
```

#### Flat YAML Format

Flat files use the same key names as CLI flags (plus `tools` as an alias for `tool`; see [examples/chatbot.yml](examples/chatbot.yml)):

```yaml
nick: "soulshack"
server: "irc.example.com"
port: 6697
channel: "#soulshack"
tls: true
admins:
  - "admin!~admin@trusted.host"
model: "anthropic/claude-sonnet-4-5-20250929"
maxtokens: default
maxcontext: 100000
sessionduration: "30m"
sandbox: true
tool:
  - "examples/tools/datetime.sh"
  - "irc__op"
```

Run with: `./soulshack --config config.yml`

### Conversations

-   One conversation per channel, or per sender in private messages (case-folded per server `CASEMAPPING`); forgotten after `--sessionduration` idle. A PM conversation is keyed by `acct:<account>` when the server sends a services account via `account-tag` (so history stays with the user across nick changes and cannot be inherited by someone else taking their nick), or `host:<nick>!<ident>@<host>` when not logged in to services (so a nick takeover does not inherit history, and a logged-out user whose host changes starts a fresh PM conversation).
-   In memory, or persisted in `--sessiondb` to survive restarts (both default to `--sessionduration off`, i.e. no idle expiry unless set). Rejoining a persisted conversation skips the join greeting.
-   Stored transcripts are not trimmed: a conversation grows until it is idle past `--sessionduration` or cleared with `/clear`. With `--sessiondb` and no expiry, set a `--sessionduration` if database size matters.
-   A changed `sessionduration` (at restart or via `/set`) applies to every stored conversation at once.
-   Request-time compaction is controlled independently by `--maxcontext`: over 90% of `--maxcontext`, polly clears read tool results, then summarizes older exchanges. The model can reread retained transcript history with `read_transcript`.
-   Large tool output and long incoming messages are stored as artifacts (`list_artifacts`, `read_artifact`); the model sees head, tail, and a receipt. Only read-only recall built-ins (`list_artifacts`, `read_artifact`, `read_transcript`) are exposed (`restore_artifact` is omitted on all turns).
-   `--maxcontext` below the minimum (about 2,100 tokens plus tool schemas) is refused at startup, `/set`, and `/tools add`.
-   A turn that cannot fit even after summarizing ends with `Stopped:`.
-   `/clear` resets the current conversation; `/set` updates settings without clearing history.
-   `/stats` inspects the conversation read-only (does not block on an active turn or extend idle expiry) and reports last model input, stored messages, and total token usage.

## Commands

| Command | Admin? | Description |
|---------|--------|-------------|
| `/help` | No | Show available commands |
| `/version` | No | Show bot version |
| `/tools` / `/tools list [namespace]` | No | List loaded tools (or tools in a specific namespace) |
| `/tools add <spec>` / `/tools load <spec>` | Yes | Add a tool at runtime (checks context budget before loading). Accepts native tool names, specs already configured with `--tool`, and paths inside a `--tooldir` directory |
| `/tools remove <pattern>` / `/tools rm <pattern>` | Yes | Remove a tool by name, namespace, or glob pattern |
| `/admins` / `/admins list` | Yes | List configured admin hostmasks |
| `/admins add <hostmask>` | Yes | Add an admin hostmask (case-insensitive) |
| `/admins remove <hostmask>` | Yes | Remove an admin hostmask (refuses removing the last remaining admin) |
| `/set <key> <value>` | Yes | Set a runtime config parameter (e.g. `model`, `prompt`, `stream`, `temperature`, `topp`, `topk`, `minp`, `presencepenalty`, `maxtokens`, `effort`, `addressed`, `maxcontext`, `sessionduration`, `chunkmax`, `apitimeout`, `showthinkingaction`, `showtoolactions`, API keys/URLs, and subagent settings; `maxtokens` and sampling params accept `off`, `default`, or `0` to clear; `sessionduration` accepts `off`; `thinkingeffort` is accepted as an alias for `effort` and `top_p` for `topp`) |
| `/get <key>` | No | Get a config parameter (API keys are masked) |
| `/stats` | No | Show conversation statistics (read-only snapshot) |
| `/clear` | Yes | Clear the current conversation and cancel any active agents for it |
| `/agents` | No | List active agents for this conversation and any configured YAML agents (registered when `--subagents` is enabled or `agents:` is configured) |

Admin masks must use full `nick!user@host` format and match case-insensitively (`*` and `?` are wildcards; all other characters are literal). Runtime admin changes last until restart.

> **Pin the user and host.** A mask is only as strong as its least specific part: `admin!*@*` makes an admin of anyone who changes their nick to `admin`. Use a host or services cloak your network guarantees (`*!*@user/yourname`, `yournick!~ident@your.host`). **Upgrading:** earlier releases compared masks as exact strings, so a mask containing `*` or `?` matched nobody; those masks are now live wildcards, so review existing `--admins` values before upgrading.

## Subagents & Configured Agents

Soulshack runs background agents through a unified unprivileged runner (`subagents.Launch`), supporting both **YAML-configured agents** (event triggers and delegation presets) and **parameterized `spawn_agent` delegation**.

### YAML `agents:` Configuration

Define named agents under the top-level `agents:` mapping in your YAML config (declaration order sets trigger priority):

```yaml
agents:
  url-watcher:
    description: "Summarize shared URLs"
    model: "anthropic/claude-haiku-4-5"
    prompt: "Summarize the linked page in one concise IRC line."
    tools: ["examples/mcp/fetch.json"]  # tool paths, names, or globs; empty/omitted = zero tools (fail-closed)
    timeout: "45s"
    max_concurrent: 2          # per-agent concurrency cap (default 4)
    rate_limit: "4/10s"        # token bucket <burst>/<interval> (default 4/2s)
    memory: "scratch"          # scratch (default) | channel
    reply: "direct"            # relay (default) | direct | silent
    delegate: false            # nil/true allows spawn_agent(agent="name")
    triggers:
      - event: "privmsg"       # privmsg | join | mode | topic
        match: "^https?://[^\\s]+"
        addressed: false       # optional: true | false
        private: false         # optional: default false (channel-only)
        channels: ["#soulshack"]
        from: ["*!*@trusted.host"]
        fallthrough: false     # true lets later agents/behaviors also run

  researcher:
    description: "Deep background research"
    effort: "medium"
    tools: ["examples/mcp/fetch.json", "examples/tools/perplexity.sh"]
    timeout: "3m"
    memory: "scratch"
    reply: "relay"
    triggers:
      - command: "!research"   # prefix token; trailing text becomes the task
```

`examples/mcp/fetch.json` starts the reference `mcp-server-fetch` MCP server through `uvx --no-cache`, which requires `uvx` to be installed; it passes `--no-cache` so `uvx` uses the sandbox's writable temp directory instead of a read-only home cache, and declares `"sandbox": {"allowNetwork": true}` because the default sandbox blocks the network.

-   **Triggers**:
    -   `privmsg` (inferred when `command`, `match`, or `addressed` is set): matches `!command` prefix tokens (stripping bot nick addressing when addressed, passing trailing arguments as the task) and/or Go regular expressions (`match`).
    -   `topic`: matches channel topic changes (with optional `match` regexp).
    -   `join`: matches channel joins (optional `target_self: true` matches the bot's own live case-folded nick).
    -   `mode`: matches channel mode changes (optional `mode: "+o"` flag filter and `target_self: true`).
    -   Common filters: `channels` (case-folded allowlist), `from` (fail-closed `nick!user@host` allowlist), `private` (channel-only unless `true`), `addressed` (`true`/`false`), and `fallthrough: true` (continue dispatching later behaviors after launching).
-   **Memory modes (`memory`)**:
    -   `scratch` *(default)*: isolated run with no prior channel transcript.
    -   `channel`: takes a lock-free read-only snapshot of recent channel history before starting the child, and for `direct`/`silent` replies appends the task and agent reply back into channel memory.
-   **Reply modes (`reply`)**:
    -   `relay` *(default)*: delivers the child's report back into the channel conversation for a **zero-tool** relay turn (`CompleteWithoutTools`); if the conversation expired or relay fails, falls back to bounded verbatim output.
    -   `direct`: sends the child's text directly to IRC using bounded chunking with no relay LLM call.
    -   `silent`: emits no IRC reply or error action (records into channel memory if `memory: "channel"`, otherwise discards quietly).
-   **Lifecycle**: Configured YAML agents are tracked by the shared agent `Tracker` even when `--subagents` is `false`, so `/agents` lists them, `/clear` cancels active runs for that conversation, and graceful shutdown drains them cleanly.

### Parameterized `spawn_agent` (`--subagents`)

When `--subagents` is enabled, the model receives `spawn_agent` and `list_agents`:

-   **Named presets**: pass `agent: "<name>"` to delegate to any configured YAML agent with `delegate` unset or `true` (delegatable presets and descriptions are automatically listed in `spawn_agent`'s tool description). Passing `tools` alongside `agent` can only **narrow** the preset's allowlist—any pattern that would grant tools outside the preset is rejected.
-   **Ad-hoc parameters**: the model can also configure spawns directly (with or without `agent`) using optional `label`, `tools`, `model`, `prompt`, `timeout` (clamped to `--subagenttimeout`, or `--apitimeout` when unset), `reply` (`relay`|`direct`|`silent`), `memory` (`scratch`|`channel`), and `effort`.
-   **Isolation & limits**: omitting `tools` on an ad-hoc spawn inherits child-safe loaded tools (excluding `spawn_agent`, `list_agents`, and channel-write IRC tools); passing explicit `tools` (or using a YAML preset) restricts the child to a standalone snapshot of only those matching child-safe tools (with empty allowlists failing closed to zero tools). Over `--subagentmax`/`--subagentmaxperchat`, the spawn is refused.
-   **Zero-tool delivery**: report relay turns (`deliver`) and `--greeting` (`JoinBehavior`) run unprivileged with zero tools (`CompleteWithoutTools`).

## Built-in Tools

Built-in tools are opt-in via `--tool <name>` or `/tools add <name>` (including polly's native `bash`, `read_file`, `list_dir`, `write_file`, `edit_file`, and `view_image`).

Native IRC tools (channel-moderation tools require configured `--admins`, an admin caller, and the bot opped):

-   `irc__op`: Grant/revoke operator status (admin-only).
-   `irc__kick`, `irc__ban` (also unbans): User management (admin-only; rejects empty targets and overly broad wildcard-only masks, including nick-less forms such as `*@*`).
-   `irc__topic`: Set channel topic (admin-only).
-   `irc__action`: Send a `/me` action to the originating channel or PM.
-   `irc__invite`: Invite users to channel (admin-only).
-   `irc__mode_set`, `irc__mode_query`: Manage or query channel modes (`irc__mode_set` is admin-only and applies the same broad-mask guard to `+b`; `irc__mode_query` restricts PM callers from leaking channel modes).
-   `irc__names`, `irc__whois`: Channel user list and cached user info (restricted for PM callers to prevent leaking channel rosters/hostmasks).

## Security Model & Sandboxing

Soulshack ships with hardened defaults:

1.  **Fail-Closed Admin Authorization**: If `--admins` is empty, **nobody** has admin privileges (admin commands and admin IRC tools are denied). `/admins remove` refuses to remove the final remaining admin.
2.  **Sandboxed Tool Execution by Default**: `--sandbox` defaults to **`true`** (disable explicitly with `--sandbox=false`, `sandbox: false` in YAML, or `SOULSHACK_SANDBOX=false`). All shell scripts, the built-in `bash` tool, and MCP servers run inside a platform sandbox.
3.  **Startup Sandbox Probing**: When `--sandbox` is enabled, soulshack verifies the platform backend exists and runs a startup probe (`sandbox.Probe`) to confirm commands can actually execute inside the sandbox; if unavailable or blocked, startup fails fast with an actionable error.
4.  **Environment Secret Scrubbing**: At startup, before configuration is read, soulshack re-executes itself in place with every `SOULSHACK_*` variable (API keys, `SOULSHACK_SASLPASS`, `SOULSHACK_CHANNELKEY`, etc.) removed from the process's launch environment, handing the values to the new image over an inherited unlinked temporary file descriptor. After configuration is loaded it also unsets them in-process, so tool subprocesses neither inherit them nor can read them back from `/proc/<pid>/environ` (Linux) or `ps e` (macOS) — whether `--sandbox` is `true` or `false`. Two limits: secrets passed as **command-line flags** stay visible in the process list, so prefer `SOULSHACK_*` variables or a YAML file for keys; and Windows only gets the in-process unset.
5.  **Unprivileged Background & Zero-Tool Passive Turns**: YAML-triggered agents and background subagent execution/delivery all run with admin privileges stripped (`UnprivilegedBackground` / `WithoutAdmin`). Subagent report relay turns (`deliver`) and `JoinBehavior` execute with zero tools (`CompleteWithoutTools`), and YAML agents default fail-closed to zero tools unless explicitly allowlisted (and `spawn_agent` with a named preset can only narrow—never widen—its tool allowlist).

### Sandbox Details

**Requirements**: `sandbox-exec` on macOS; on Linux a root-owned, regular `/usr/bin/bwrap` (bubblewrap) — a `bwrap` elsewhere on `PATH` or a symlink is not accepted.

**Platforms without a backend**: Windows (and non-macOS/Linux platforms such as FreeBSD) have no sandbox backend, so the default `--sandbox=true` stops startup; pass `--sandbox=false` there (tools then run unsandboxed, so rely on other isolation). On Linux, bubblewrap is accepted at `/usr/bin/bwrap` or, on NixOS, `/run/current-system/sw/bin/bwrap` (resolved strictly through root-owned directories and symlinks).

**Default policy** (applied to every sandboxed tool):

-   Writes allowed only under the OS temp directory.
-   Outbound network blocked.
-   Sensitive paths blocked from reads: `~/.ssh`, `~/.gnupg`, `~/.aws`, `~/.azure`, `~/.config/gcloud`, `~/.kube`, `~/.docker/config.json`, `~/.npmrc`, `~/.config/gh`, `~/.netrc`, `~/.git-credentials`, macOS keychains, and other credential stores.
-   `POLLYTOOL_*`, `AWS_*`, and credential-shaped environment variables (`*_API_KEY`, `*_TOKEN`, `*_SECRET`, `*_PASSWORD`, etc.) are stripped by pollytool in addition to soulshack's startup scrubbing of all `SOULSHACK_*` variables.
-   Each sandboxed tool's description gets a `[sandboxed]` suffix so the model knows it is restricted.

**Per-tool overrides** — shell scripts declare a `sandbox` field in their `--schema` output; MCP server JSON files add it alongside `command`/`args`:

```json
"sandbox": true
"sandbox": { "allowNetwork": true, "writablePaths": ["/tmp/data"] }
"sandbox": { "denyWrite": true }
"sandbox": { "allowEnv": ["HOME", "PATH"] }
"sandbox": { "allowNetwork": true, "passEnv": ["PERPLEXITY_API_KEY"] }
```

Absence of the field uses the default policy above. Native IRC tools (`irc__op`, `irc__kick`, etc.) run in-process and are unaffected.

The sandbox itself lives in pollytool — for the full config schema, merge semantics, and per-platform backend details see [pollytool's Sandboxing section](https://github.com/alexschlessinger/pollytool#sandboxing) and [API.md](https://github.com/alexschlessinger/pollytool/blob/main/API.md).

## Documentation

-   [Contributing](docs/contributing.md): Guide for adding commands and tools.
-   [Architecture](docs/architecture.md): High-level system overview.

---
*Named as tribute to my old friend dayv, sp0t, who i think of often.*
