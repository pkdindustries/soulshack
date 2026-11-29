# Soulshack User Guide

![soulshack](docs/images/logo.png)

**Soulshack** is an advanced IRC chatbot powered by LLMs, designed to bridge traditional chat with modern AI capabilities.

## Features

-   **Multi-Provider Support**: Works with OpenAI, Anthropic, Google Gemini, DeepSeek, OpenRouter, Hugging Face, and Ollama.
-   **Unified Tool System**: Supports shell scripts, MCP servers, built-in filesystem/shell tools, and native IRC tools.
-   **Hardened by Default**: Platform sandboxing enabled by default, fail-closed admin controls, startup environment secret scrubbing, and full TLS + SASL support.
-   **Conversation Management**: Per-channel and per-PM memory with configurable context budgets, bounded retention, idle expiry, and optional SQLite persistence.
-   **Streaming & Resilience**: Real-time IRC-chunked responses, panic recovery, graceful shutdown draining, and exponential-backoff reconnection.
-   **Passive Mode & Subagents**: Optional URL watching, op watching, and background child agents.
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
      --admins "admin!*@*" \
      --model openai/gpt-5.1 \
      --openaikey "sk-..." \
      --maxtokens 4096 \
      --temperature 1 \
      --apitimeout 5m \
      --tool "examples/tools/datetime.sh" \
      --tool "irc__op" \
      --thinkingeffort off \
      --urlwatcher \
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
      --admins "admin!*@*" \
      --model openai/gpt-5.1 \
      --openaikey "sk-..." \
      --maxtokens 4096 \
      --temperature 1 \
      --apitimeout 5m \
      --thinkingeffort off \
      --urlwatcher \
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
| `--maxtokens` | `16384` | `SOULSHACK_MAXTOKENS` | Max tokens per response |
| `--temperature` | `0.7` | `SOULSHACK_TEMPERATURE` | Sampling temperature (0–2) |
| `--top_p` | `1.0` | `SOULSHACK_TOP_P` | Nucleus sampling parameter (0–1) |
| `--thinkingeffort` | `off` | `SOULSHACK_THINKINGEFFORT` | Reasoning effort: `off`, `dynamic`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`, or a token budget |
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
| `--urlwatcher` | `false` | `SOULSHACK_URLWATCHER` | Enable passive URL watching in channels |
| `--urlwatchersilent` | `false` | `SOULSHACK_URLWATCHERSILENT` | Run URL watcher on a scratch conversation without posting a reply |
| `--opwatcher` | `false` | `SOULSHACK_OPWATCHER` | Respond when the bot is opped or deopped |
| `--maxcontext` | `0` | `SOULSHACK_MAXCONTEXT` | Per-request token budget; history is compacted to fit (`0` = unlimited) |
| `-S, --sessionduration` | `10m` (`0` with `--sessiondb`) | `SOULSHACK_SESSIONDURATION` | Idle time before a conversation is forgotten (`0` = never) |
| `--sessiondb` | | `SOULSHACK_SESSIONDB` | SQLite file for persistent conversations (empty = in-memory) |
| `-m, --chunkmax` | `350` | `SOULSHACK_CHUNKMAX` | Max characters per IRC message chunk (`0` = default, or >= 4) |
| `--subagents` | `false` | `SOULSHACK_SUBAGENTS` | Offer background child agents via `spawn_agent` |
| `--subagentmodel` | | `SOULSHACK_SUBAGENTMODEL` | Child agent model (empty inherits bot model) |
| `--subagenttimeout` | `15m` | `SOULSHACK_SUBAGENTTIMEOUT` | Child agent execution time limit |
| `--subagentmax` | `4` | `SOULSHACK_SUBAGENTMAX` | Max concurrent child agents globally (`0` = unlimited) |
| `--subagentmaxperchat` | `2` | `SOULSHACK_SUBAGENTMAXPERCHAT` | Max concurrent child agents per conversation (`0` = unlimited) |

`--urlwatcher` ignores private messages, runs unprivileged in the channel's conversation, is concurrency-bounded, and cannot spawn child agents. `--urlwatchersilent` runs unqueued on a scratch conversation, withholds channel-acting IRC tools, and discards the result.

`--opwatcher` sends the MODE event to the model as `(nick:alice) MODE #channel +o soulshack` in the channel's conversation without allowing subagent spawning.

### YAML Configuration

Soulshack strictly validates YAML configuration files: **unknown keys, duplicate settings, multi-document streams, and invalid values are rejected at startup** (no keys are silently ignored).

Both **nested** and **flat** YAML formats are supported (you can use either style, provided no setting is specified twice).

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
  urlwatcher: false
  urlwatchersilent: false
  opwatcher: false
  showthinkingaction: true
  showtoolactions: true
  subagents: false
  subagentmodel: ""
  subagenttimeout: "15m"
  subagentmax: 4
  subagentmaxperchat: 2

model:
  model: "openai/gpt-5.1"
  maxtokens: 16384
  temperature: 0.7
  top_p: 1.0
  thinkingeffort: "off"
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
maxtokens: 16384
maxcontext: 100000
sessionduration: "30m"
sandbox: true
tool:
  - "examples/tools/datetime.sh"
  - "irc__op"
```

Run with: `./soulshack --config config.yml`

### Conversations

-   One conversation per channel, or per nick in private messages (case-folded per server `CASEMAPPING`); forgotten after `--sessionduration` idle.
-   In memory (`10m` default expiry), or persisted in `--sessiondb` to survive restarts (`0` / no expiry unless `--sessionduration` is explicitly set). Rejoining a persisted conversation skips the join greeting.
-   Stored transcripts are bounded by default retention limits (500 messages / 4 MiB transcript / 16 MiB artifacts per conversation) so long-lived sessions and SQLite databases do not grow without bound.
-   Request-time compaction is controlled independently by `--maxcontext`: over 90% of `--maxcontext`, polly clears read tool results, then summarizes older exchanges. The model can reread retained transcript history with `read_transcript`.
-   Large tool output and long incoming messages are stored as artifacts (`read_artifact`); the model sees head, tail, and a receipt.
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
| `/tools add <spec>` / `/tools load <spec>` | Yes | Add a tool at runtime (checks context budget before loading) |
| `/tools remove <pattern>` / `/tools rm <pattern>` | Yes | Remove a tool by name, namespace, or glob pattern |
| `/admins` / `/admins list` | Yes | List configured admin hostmasks |
| `/admins add <hostmask>` | Yes | Add an admin hostmask (case-insensitive) |
| `/admins remove <hostmask>` | Yes | Remove an admin hostmask (refuses removing the last remaining admin) |
| `/set <key> <value>` | Yes | Set a runtime config parameter (e.g. `model`, `prompt`, `stream`, `temperature`, `top_p`, `maxtokens`, `thinkingeffort`, `addressed`, `maxcontext`, `sessionduration`, `chunkmax`, `apitimeout`, `urlwatcher`, `urlwatchersilent`, `opwatcher`, `showthinkingaction`, `showtoolactions`, API keys/URLs, and subagent settings) |
| `/get <key>` | No | Get a config parameter (API keys are masked) |
| `/stats` | No | Show conversation statistics (read-only snapshot) |
| `/clear` | Yes | Clear the current conversation |
| `/agents` | No | List child agents still working for this conversation (only registered when `--subagents` is enabled) |

Admin masks must use full `nick!user@host` format and match case-insensitively (`*` and `?` are wildcards; all other characters are literal). Runtime admin changes last until restart.

## Subagents

`--subagents` offers the model `spawn_agent`, which runs a task in a background child agent.

-   The spawning turn ends at once; the child's report returns as a new unprivileged turn and the bot answers it. If the conversation has expired, the report is posted as is.
-   A child sees only its brief. It inherits the bot's loaded tools except channel-acting IRC tools, and cannot spawn. Report turns cannot spawn either.
-   `list_agents` (for the model) and `/agents` list running children for the current conversation; other conversations' children are counted, not named.
-   Anyone can trigger a spawn. Over `--subagentmax`/`--subagentmaxperchat`, the model is told to wait.
-   Children always run on `--subagentmodel` (or the bot's model when unset).

## Built-in Tools

Built-in tools are opt-in via `--tool <name>` or `/tools add <name>` (including polly's native `bash`, `read_file`, `list_dir`, `write_file`, `edit_file`, and `view_image`).

Native IRC tools (channel-moderation tools require configured `--admins`, an admin caller, and the bot opped):

-   `irc__op`: Grant/revoke operator status (admin-only).
-   `irc__kick`, `irc__ban` (also unbans): User management (admin-only; rejects empty targets and overly broad wildcard-only masks).
-   `irc__topic`: Set channel topic (admin-only).
-   `irc__action`: Send a `/me` action to the originating channel or PM.
-   `irc__invite`: Invite users to channel (admin-only).
-   `irc__mode_set`, `irc__mode_query`: Manage or query channel modes (`irc__mode_set` is admin-only; `irc__mode_query` restricts PM callers from leaking channel modes).
-   `irc__names`, `irc__whois`: Channel user list and cached user info (restricted for PM callers to prevent leaking channel rosters/hostmasks).

## Security Model & Sandboxing

Soulshack ships with hardened defaults:

1.  **Fail-Closed Admin Authorization**: If `--admins` is empty, **nobody** has admin privileges (admin commands and admin IRC tools are denied). `/admins remove` refuses to remove the final remaining admin.
2.  **Sandboxed Tool Execution by Default**: `--sandbox` defaults to **`true`** (disable explicitly with `--sandbox=false`, `sandbox: false` in YAML, or `SOULSHACK_SANDBOX=false`). All shell scripts, the built-in `bash` tool, and MCP servers run inside a platform sandbox.
3.  **Startup Sandbox Probing**: When `--sandbox` is enabled, soulshack verifies the platform backend exists and runs a startup probe (`sandbox.Probe`) to confirm commands can actually execute inside the sandbox; if unavailable or blocked, startup fails fast with an actionable error.
4.  **Environment Secret Scrubbing**: After configuration is loaded at startup and before any tool `--schema` discovery or subprocess launch, soulshack scrubs all `SOULSHACK_*` environment variables (API keys, `SOULSHACK_SASLPASS`, `SOULSHACK_CHANNELKEY`, etc.) from the process environment so tool subprocesses cannot read them — whether `--sandbox` is `true` or `false`.
5.  **Unprivileged Background Turns**: Passive URL analysis and background subagent report turns execute with admin privileges stripped (`UnprivilegedBackground` / `WithoutAdmin`). Passive and child turns cannot spawn subagents, and silent URL / child turns withhold channel-acting IRC tools.

### Sandbox Details

**Requirements**: `sandbox-exec` on macOS, `bwrap` (bubblewrap) on Linux.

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
```

Absence of the field uses the default policy above. Native IRC tools (`irc__op`, `irc__kick`, etc.) run in-process and are unaffected.

The sandbox itself lives in pollytool — for the full config schema, merge semantics, and per-platform backend details see [pollytool's Sandboxing section](https://github.com/alexschlessinger/pollytool#sandboxing) and [API.md](https://github.com/alexschlessinger/pollytool/blob/main/API.md).

## Documentation

-   [Contributing](docs/contributing.md): Guide for adding commands and tools.
-   [Architecture](docs/architecture.md): High-level system overview.

---
*Named as tribute to my old friend dayv, sp0t, who i think of often.*
