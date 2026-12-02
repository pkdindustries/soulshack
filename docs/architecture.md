# Soulshack Architecture

## System Overview

Soulshack is an IRC bot designed to bridge traditional IRC chat with modern LLM capabilities. It uses a modular, acyclic package layout to handle IRC events, manage bounded persistent or in-memory conversations, run background subagents, and invoke LLM tools inside hardened trust boundaries.

A key feature is its **Unified Tool System** (backed by `pollytool`), which abstracts native Go tools, shell scripts, and MCP servers behind a single registry with capability metadata and platform sandboxing.

## Component Diagram

<img src="images/diagram.png" alt="Soulshack Architecture" width="25%">

## Package Dependency Graph

Internal packages form a strict DAG with zero circular dependencies:

```mermaid
flowchart TD
    cmd["cmd/soulshack"] --> bot["internal/bot"]
    cmd --> config["internal/config"]

    bot --> behaviors["internal/behaviors"]
    bot --> commands["internal/commands"]
    bot --> config
    bot --> core["internal/core"]
    bot --> irc["internal/irc"]
    bot --> llm["internal/llm"]
    bot --> memory["internal/memory"]
    bot --> subagents["internal/subagents"]

    behaviors --> commands
    behaviors --> config
    behaviors --> core
    behaviors --> irc
    behaviors --> llm
    behaviors --> memory
    behaviors --> subagents

    commands --> config
    commands --> core
    commands --> irc
    commands --> llm
    commands --> subagents

    subagents --> config
    subagents --> core
    subagents --> llm
    subagents --> memory

    llm --> config
    llm --> core
    llm --> memory

    irc --> config
    irc --> core

    core --> config
    core --> memory

    testutil["internal/testutil"] --> config
    testutil --> core
    testutil --> memory
```

Key architectural boundaries:
-   `internal/llm` **does not import `internal/irc`**. Channel-acting tools are identified via the `core.ChannelWriteTool` capability interface (`WritesChannel() bool`, `core.IsChannelWriteTool`, `core.ChannelWriteTools`), implemented by `internal/irc`'s tool wrapper.
-   `internal/core` **does not import `lmittmann/tint`**. Process logging uses an atomic logger store (`core.SetLogger` / `core.GetLogger`), while `tint` colorized handler wiring lives in `internal/bot/logger.go`.
-   `internal/testutil` provides thread-safe test mocks (`MockChatContext`, `MockLLM`, `MockSystem`) without shadowing Go's standard `testing` package.

## Request Lifecycle & Runtime Resilience

1.  **Event Reception & Tracking**: A single `ALL_EVENTS` handler registered with `girc` checks `behaviorRegistry.Handles(e.Command)` and immediately dispatches matching events into `sys.Go(...)`. Dispatching synchronously into `sys.Go` ensures every active event handler is registered on `System`'s wait group before `girc` returns, eliminating shutdown drain races.
2.  **Panic Recovery**: Both `girc.Config.RecoverFunc` (for `girc` handlers) and a per-handler `defer recover()` inside `sys.Go` catch panics and log them with full stack traces so a fault in one event never crashes the bot process.
3.  **Context Creation**: `irc.NewChatContext` pins a request-level configuration snapshot, creates a request-scoped logger (`request_id`, `channel`, `source`), and cancels when either the bot run context or `System`'s close context cancels.
4.  **Behavior Dispatch**: `behaviors.Registry.Process` iterates registered behaviors for the event command. First behavior whose `Check()` returns `true` runs `Execute()`. Dispatch stops there unless the behavior implements the optional `FallthroughBehavior` interface and `ShouldFallthrough()` returns `true`, in which case later matching behaviors also execute.
5.  **Execution**:
    -   **Configured YAML agents (`AgentBehavior`)**: stateless, race-free trigger matching over `privmsg`/`join`/`mode`/`topic` (with `command`, `match`, `channels`, `from`, `private`, `addressed`, `mode`, `target_self`, and `fallthrough` filters), bounded by a per-agent concurrency semaphore and token-bucket rate limiter, launching via `subagents.Launch` with `RestrictTools: true` (empty `tools:` = zero tools).
    -   **Commands** (via `AddressedBehavior` / `NonAddressedBehavior`) check admin permissions before leasing any conversation, then dispatch stateless commands directly or lease a conversation turn for conversation commands and LLM completions.
    -   **Passive behaviors**: `JoinBehavior` runs unprivileged with **zero tools** (`llm.CompleteWithoutTools`).
    -   **Lifecycle behaviors** (`Connected`, `NickError`, `ChannelError`) handle channel joins and IRC connection error handling.

### Behavior Priority

Registration order in `internal/bot/run.go` determines priority (first-match-wins unless `FallthroughBehavior` continues):

1.  Lifecycle: `Connected`, `NickError`, `ChannelError`
2.  Configured YAML agents (`AgentBehavior`), in YAML declaration order (for agents with triggers)
3.  Built-in join greeting: `Join`
4.  Chat fallback: `Addressed`, `NonAddressed`

For example, a YAML agent with `command: "!research"` handles `!research ...` before `NonAddressedBehavior`, while a YAML agent with `fallthrough: true` launches its background task and still lets subsequent YAML agents or chat behaviors process the event.

### Reconnect Loop & Graceful Shutdown

`bot.Run` manages the IRC connection and process lifecycle:

-   **Shutdown watcher**: A child `runCtx` cancels on either parent `ctx` cancellation (`SIGINT`/`SIGTERM`, triggering `ircClient.Quit`) or early `bot.Run` exit (triggering `ircClient.Close` and waiting for the watcher goroutine to exit, preventing goroutine leaks).
-   **Reconnect loop**:
    -   Reconnects on both connection errors **and** unexpected clean `Connect() == nil` server disconnects unless `ctx.Err() != nil` or `fatalErr` fired.
    -   Resets the consecutive retry counter only after a session that reached `girc.CONNECTED` and stayed up for 60s, so transient disconnects over long uptimes never permanently exhaust `maxRetries`, while a session the server drops moments after welcome keeps backing off instead of reconnecting every ~2s.
    -   Uses capped exponential backoff with jitter (`2s` base doubling up to `60s` cap, `±25%` jitter), gives up after 8 consecutive failed or unstable attempts (about three minutes), and exits immediately if `ctx` cancels or `fatalErr` fires during backoff.
-   **Graceful drain (`System.Close(ctx)`)**: Deferred in `bot.Run` with a bounded shutdown timeout (`10s`). Marks the system closing (rejecting new `Go`, `AddTool`, and `RemoveTool` work), cancels the system run context, waits for all tracked goroutines and in-flight tool mutations to drain within `ctx`, and then closes `ToolRegistry` (terminating MCP servers/tool resources) and `Memory` (stopping background sweeps and closing SQLite).

## Key Interfaces

### Decomposed `ChatContextInterface`

`core.ChatContextInterface` (`internal/core/interfaces.go`) is composed from narrow role interfaces so callers depend only on what they need:

-   `EventContext`: `IsAddressed`, `IsAdmin`, `IsPrivate`, `GetCommand`, `GetSource`, `GetArgs`, `GetConversationKey`
-   `MessageSender`: `Reply`, `ReplyAction`, `SendAction`, `NewChunkWriter`
-   `ChannelModerator`: `Join`, `JoinWithKey`, `Nick`, `FatalError`, `SetMode`, `Kick`, `Ban`, `Unban`, `Invite`, `Topic`
-   `ChannelQuerier`: `GetUser`, `GetChannel`, `GetChannelUsers`, `GetBotNick`, `GetServerOption`
-   `ConfigProvider` / `RuntimeContext`: `GetConfig`, `GetSystem`, `GetLogger`

Plus context-derivation methods:
-   `Background(timeout)`: derives a context outliving the event with only the deadline changed.
-   `WithoutAdmin()`: returns a copy with `IsAdmin()` permanently `false`.
-   `UnprivilegedBackground(timeout)`: combines `Background` and `WithoutAdmin`, preserving unprivileged status across further derivations and `core.ChatFromContext`.

### Command Split & `Turn` Invariants

Commands (`internal/commands/command.go`) share a base `Command` interface (`Name() string`, `AdminOnly() bool`) and implement one of two execution interfaces:

-   `StatelessCommand` (`Execute(ctx core.ChatContextInterface)`): runs directly via `Registry.DispatchStateless(ctx)` without leasing a conversation (`/help`, `/version`, `/tools`, `/admins`, `/set`, `/get`, `/stats`, `/agents`).
-   `ConversationCommand` (`ExecuteTurn(turn *core.Turn)`): runs via `Registry.DispatchTurn(turn)` inside `core.WithConversation` (`/clear`, default chat completion).

`core.Turn` embeds `ChatContextInterface` plus a **guaranteed non-nil** `*memory.Conversation`:
-   Overrides `Value(core.ChatKey())` to return `*Turn` itself so `core.ChatFromContext(turn)` never unwraps `Turn` or loses stripped privileges on the underlying context.
-   `core.WithConversation` queues behind an active turn on the conversation key and reports typed errors (`memory.ErrConversationBusy`, `context.DeadlineExceeded`, `context.Canceled`, or storage errors) to `onError`.
-   `core.InspectConversation` and `core.PeekConversationUsage` provide read-only views without creating sessions, acquiring turn leases, or refreshing `LastUsed`.

### `System`

`core.System` (`internal/bot/system.go`) owns singleton services and coordinates all runtime mutations:

-   `Config` (`config.Store`): lock-free snapshots for readers; `UpdateConfig` atomically validates, syncs `Memory.SetBudget` / `Memory.SetTTL`, and rebuilds `PollyLLM` (stored in an `atomic.Pointer`) only when `APIConfig` fields change.
-   `ToolRegistry`: `AddTool` and `RemoveTool` serialize tool I/O under `toolMu` (strict lock order `toolMu -> config.Store.mu`, never holding the config write lock across I/O) and track active mutations against `Close`.
-   `Memory` (`internal/memory`): a thin layer over polly sessions: per-conversation turn queue, budget, and a usage cache.
-   `Agents` (`internal/subagents`): background agent `Tracker`, instantiated whenever `--subagents` is enabled **or** `cfg.Agents` is non-empty so `/agents`, `/clear` (`CancelSession`), and `Close` drain both spawned and YAML-triggered agents (`spawn_agent` / `list_agents` tools are registered only when `--subagents` is enabled).
-   `Go(fn)` / `Close(ctx)`: lifecycle-tracked goroutine spawner and graceful shutdown coordinator.

### Conversations & Memory (`internal/memory`)

-   One `pollytool` session per conversation key (channel, or PM `acct:<account>` when the server sends `account-tag` / `host:<nick>!<ident>@<host>` when unauthenticated, case-folded per server `CASEMAPPING`), leased to one turn at a time.
-   Stored in `--sessiondb` (SQLite, default TTL `0`) or in memory (default TTL `10m`).
-   **Queues & caches** (stored transcripts are not trimmed; request size is bounded by `maxcontext` compaction, storage by idle expiry and `/clear`):
    -   Per-key waiter queues are bounded (default `16`), returning `memory.ErrConversationBusy` under burst load.
    -   Idle metadata (`ContextUsage` and known keys) is stored in a bounded LRU cache (default `1024` entries); active turn slots exist in memory only while leased or waited on.
-   **Expiry**: polly owns it. The store reads the conversations' TTL live from `Memory` (`StoreConfig.NamedSessionTTL`), so `--sessionduration` / `/set sessionduration` applies to every stored conversation at once: polly retires an idle one when it is next acquired, hides it from `/stats`, and deletes it in its background sweep (`1m` interval). Scratch sessions carry a `1h` orphan TTL.
-   **Request-time budget (`internal/llm/budget.go`)**:
    -   Polly's floor (system prompt + tool schemas) is sent whole; `llm.MinContext` = floor + message floor + one page, enforced at startup, `/set`, and `/tools add`.
    -   Long incoming messages and large tool outputs spill to artifacts (`list_artifacts`, `read_artifact`); over 90% of `maxcontext`, polly clears read tool results and then summarizes older exchanges (`read_transcript` reaches retained history). Only read-only recall built-ins are offered (`restore_artifact` is omitted on all turns).
    -   A failed turn keeps partial output and replies `Stopped:`.

### `LLM` & Unified Agent Runner (`internal/subagents`)

`LLM` (`internal/llm/polly.go`, `completion.go`, `subagent.go`) abstracts the AI provider:
-   `ChatCompletionStream(turn, req)`: returns `core.CompletionStream{Chunks, Done}`. Callers drain `Chunks` before reading `Done`; both close after conversation history is persisted.
-   `CompleteWithoutTools(turn, msg)`: zero tools, empty standalone registry, `DisableTools: true`, and no polly built-ins; used by `subagents` relay delivery (`deliver`) and `JoinBehavior`.
-   `CompleteWithAllowedTools(turn, msg, allowPatterns)`: standalone snapshot registry matching `path.Match` patterns while unconditionally excluding `spawn_agent` and `ChannelWriteTool`, failing closed to zero tools when empty or unmatched.
-   `RunSubagent(ctx, spec)`: runs an isolated child agent on a standalone snapshot registry with optional `Model`, `Prompt`, `ThinkingEffort`, `MaxTokens`, `Temperature`, sampling overrides (`TopP`, `TopK`, `MinP`, `PresencePenalty`), `Timeout`, `History`, and fail-closed `RestrictTools` semantics. Sampling controls inherit from the bot only when the child runs on the same model; children on a different model start at provider defaults unless they configure their own sampling overrides.

`subagents.Launch` (`internal/subagents/subagents.go`) unifies execution for both parameterized `spawn_agent` (named YAML presets with strict narrowing-only tool enforcement, or ad-hoc overrides with operator-clamped `timeout`) and YAML-triggered `AgentBehavior`:
-   Validates tools synchronously (`llm.ValidateSubagentToolsRestricted`) before admitting to `Tracker` or announcing `"delegating:"`.
-   Snapshots channel history lock-free via `core.InspectConversation` before launch when `memory == "channel"`.
-   Runs unprivileged via `UnprivilegedBackground` and `sys.Go`, guaranteeing `OnFinish` runs once (even on synchronous errors) so caller semaphores never leak.
-   Supports `reply: "relay"` (zero-tool `CompleteWithoutTools` relay turn with bounded verbatim fallback), `reply: "direct"` (bounded direct IRC output, optionally recording task + reply to channel memory), and `reply: "silent"` (no IRC output, optionally recording to channel memory).

## Trust Boundaries

1.  **Configuration & Secrets**:
    -   Strict YAML parser rejects unknown/duplicate keys (including inside `agents:` and `triggers:`) and validates all ranges/hostmasks/patterns/regexes before connecting.
    -   `main` re-executes the binary in place (same PID) with all `SOULSHACK_*` variables stripped from the launch environment and passes their values to the new image over an inherited unlinked temporary file descriptor (`hideLaunchEnv`), so they are absent from `/proc/<pid>/environ` and `KERN_PROCARGS2`; `bot.NewSystem` then unsets the Go-level copies before sandbox probing, tool `--schema` discovery, or subprocess execution (protecting API keys, SASL passwords, and channel keys in both `--sandbox=true` and `--sandbox=false` modes). Secrets given as command-line flags remain visible in `argv`, and non-Unix builds only get the in-process unset.
    -   `/set` redacts secret settings before debug logging; `/get` masks API keys.
2.  **Admin Authorization**:
    -   Fail-closed by default: empty `--admins` denies all admin commands and admin IRC tools.
    -   Admin checks run before leasing conversations so non-admins cannot queue or allocate sessions on admin commands.
    -   `/admins remove` refuses removing the last admin.
3.  **Tool & Subprocess Containment**:
    -   `--sandbox` defaults to `true`; `NewSystem` probes the platform sandbox (`sandbox.Probe`) at startup and fails fast if the runtime cannot execute sandboxed commands.
    -   Channel-write IRC tools (`irc__op`, `irc__kick`, `irc__ban`, `irc__mode_set`, `irc__invite`, `irc__topic`, `irc__action`) declare `WritesChannel() == true` and are unconditionally withheld from `CompleteWithAllowedTools` and child subagents (even under `"*"`).
    -   YAML-configured agents run with `RestrictTools: true` (omitted/empty `tools:` = zero tools). When `spawn_agent` references a named preset, caller-supplied `tools` can only narrow the preset's allowlist (widening is refused) and caller-supplied `timeout` is clamped to the operator cap.
    -   PM callers cannot spoof `irc__action` into configured channels or leak channel rosters/modes/hostmasks via `irc__names`, `irc__mode_query`, or `irc__whois`.
4.  **Unprivileged Background & Zero-Tool Passive Execution**:
    -   YAML-triggered agents and background subagent execution/delivery all run under `UnprivilegedBackground` / `WithoutAdmin` (`IsAdmin() == false`), preventing untrusted content from escalating to admin privileges.
    -   `JoinBehavior` and `subagents` report relay turns (`deliver`) run with zero tools (`CompleteWithoutTools`), eliminating tool execution on passive/relay turns.
