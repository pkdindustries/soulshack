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
    behaviors --> core
    behaviors --> irc
    behaviors --> llm
    behaviors --> memory

    commands --> config
    commands --> core
    commands --> irc
    commands --> llm
    commands --> subagents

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
4.  **Behavior Dispatch**: `behaviors.Registry.Process` iterates registered behaviors for the event command. First behavior whose `Check()` returns `true` wins and runs `Execute()`.
5.  **Execution**:
    -   **Commands** (via `AddressedBehavior` / `NonAddressedBehavior`) check admin permissions before leasing any conversation, then dispatch stateless commands directly or lease a conversation turn for conversation commands and LLM completions.
    -   **Passive behaviors** (`URLBehavior`, `OpBehavior`, `JoinBehavior`) run non-delegating completions (`llm.CompleteWithoutDelegating`). `URLBehavior` ignores PMs, runs unprivileged via `UnprivilegedBackground`, and bounds concurrent work via `sys.Go`.
    -   **Lifecycle behaviors** (`Connected`, `NickError`, `ChannelError`) handle channel joins and IRC connection error handling.

### Behavior Priority

Registration order in `internal/bot/run.go` determines priority (first-match-wins):

1.  Lifecycle: `Connected`, `NickError`, `ChannelError`
2.  Passive: `URL`, `Op`, `Join`
3.  Chat: `Addressed`, `NonAddressed`

For example, a non-addressed channel message containing a URL is handled by `URLBehavior` rather than `NonAddressedBehavior`, while private messages bypass `URLBehavior` and go straight to chat/command handling.

### Reconnect Loop & Graceful Shutdown

`bot.Run` manages the IRC connection and process lifecycle:

-   **Shutdown watcher**: A child `runCtx` cancels on either parent `ctx` cancellation (`SIGINT`/`SIGTERM`, triggering `ircClient.Quit`) or early `bot.Run` exit (triggering `ircClient.Close` and waiting for the watcher goroutine to exit, preventing goroutine leaks).
-   **Reconnect loop**:
    -   Reconnects on both connection errors **and** unexpected clean `Connect() == nil` server disconnects unless `ctx.Err() != nil` or `fatalErr` fired.
    -   Resets the consecutive retry counter whenever `girc.CONNECTED` fires, so transient disconnects over long uptimes never permanently exhaust `maxRetries`.
    -   Uses capped exponential backoff with jitter (`2s` base doubling up to `60s` cap, `±25%` jitter) and exits immediately if `ctx` cancels or `fatalErr` fires during backoff.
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
-   Overrides `Reply`, `ReplyAction`, and `SendAction` to honor `Turn.Silent`.
-   Overrides `Value(core.ChatKey())` to return `*Turn` itself so `core.ChatFromContext(turn)` never unwraps `Turn` or bypasses `Silent`.
-   `core.WithConversation` queues behind an active turn on the conversation key and reports typed errors (`memory.ErrConversationBusy`, `context.DeadlineExceeded`, `context.Canceled`, or storage errors) to `onError`.
-   `core.WithDetachedConversation` runs on an unqueued scratch session (`Memory.WithScratch`) discarded after completion.
-   `core.InspectConversation` and `core.PeekConversationUsage` provide read-only views without creating sessions, acquiring turn leases, or refreshing `LastUsed`.

### `System`

`core.System` (`internal/bot/system.go`) owns singleton services and coordinates all runtime mutations:

-   `Config` (`config.Store`): lock-free snapshots for readers; `UpdateConfig` atomically validates, syncs `Memory.SetBudget` / `Memory.SetTTL`, and rebuilds `PollyLLM` (stored in an `atomic.Pointer`) only when `APIConfig` fields change.
-   `ToolRegistry`: `AddTool` and `RemoveTool` serialize tool I/O under `toolMu` (strict lock order `toolMu -> config.Store.mu`, never holding the config write lock across I/O) and track active mutations against `Close`.
-   `Memory` (`internal/memory`): conversations, artifacts, retention limits, budgets, and expiry sweeps.
-   `Agents` (`internal/subagents`): optional background child agent tracker (nil when `--subagents` is disabled).
-   `Go(fn)` / `Close(ctx)`: lifecycle-tracked goroutine spawner and graceful shutdown coordinator.

### Conversations & Memory (`internal/memory`)

-   One `pollytool` session per conversation key (channel or PM nick, case-folded per server `CASEMAPPING`), leased to one turn at a time.
-   Stored in `--sessiondb` (SQLite, default TTL `0`) or in memory (default TTL `10m`).
-   **Bounded retention & queues**:
    -   Per-conversation retention caps (defaults: `500` messages, `4 MiB` transcript bytes, `16 MiB` preserved artifacts on trim) prevent unbounded memory/SQLite growth independently of request-time `maxcontext`.
    -   Per-key waiter queues are bounded (default `16`), returning `memory.ErrConversationBusy` under burst load.
    -   Idle metadata (`ContextUsage` and known keys) is stored in a bounded LRU cache (default `1024` entries); active turn slots exist in memory only while leased or waited on.
-   **Expiry**: A background cleanup loop (`1m` interval, serialized via `sweepMu`) sweeps idle sessions against the live TTL. Each candidate acquires its per-key slot and re-verifies `LastUsed` and live TTL before deletion, preventing TOCTOU data loss with concurrent turns. Named sessions use dynamic live-TTL expiry; scratch sessions carry a `1h` orphan TTL.
-   **Request-time budget (`internal/llm/budget.go`)**:
    -   Polly's floor (system prompt + tool schemas) is sent whole; `llm.MinContext` = floor + message floor + one page, enforced at startup, `/set`, and `/tools add`.
    -   Long incoming messages and large tool outputs spill to artifacts (`read_artifact`); over 90% of `maxcontext`, polly clears read tool results and then summarizes older exchanges (`read_transcript` reaches retained history).
    -   A failed turn keeps partial output and replies `Stopped:`.

### `LLM`

Abstracts the AI provider (`internal/llm/polly.go`):
-   `ChatCompletionStream(turn, req)`: returns `core.CompletionStream{Chunks, Done}`. Callers drain `Chunks` before reading `Done`; both close after conversation history is persisted.
-   `RunSubagent(ctx, spec)`: runs an isolated child agent with a derived tool registry (excluding channel-write tools and `spawn_agent`) and scratch artifact store.

## Trust Boundaries

1.  **Configuration & Secrets**:
    -   Strict YAML parser rejects unknown/duplicate keys and validates all ranges/hostmasks before connecting.
    -   `bot.NewSystem` scrubs all `SOULSHACK_*` environment variables from the process environment before sandbox probing, tool `--schema` discovery, or subprocess execution (protecting API keys, SASL passwords, and channel keys in both `--sandbox=true` and `--sandbox=false` modes).
    -   `/set` redacts secret settings before debug logging; `/get` masks API keys.
2.  **Admin Authorization**:
    -   Fail-closed by default: empty `--admins` denies all admin commands and admin IRC tools.
    -   Admin checks run before leasing conversations so non-admins cannot queue or allocate sessions on admin commands.
    -   `/admins remove` refuses removing the last admin.
3.  **Tool & Subprocess Containment**:
    -   `--sandbox` defaults to `true`; `NewSystem` probes the platform sandbox (`sandbox.Probe`) at startup and fails fast if the runtime cannot execute sandboxed commands.
    -   Channel-write IRC tools (`irc__op`, `irc__kick`, `irc__ban`, `irc__mode_set`, `irc__invite`, `irc__topic`, `irc__action`) declare `WritesChannel() == true` and are withheld from silent URL turns and child subagents.
    -   PM callers cannot spoof `irc__action` into configured channels or leak channel rosters/modes/hostmasks via `irc__names`, `irc__mode_query`, or `irc__whois`.
4.  **Unprivileged Background Execution**:
    -   Passive URL analysis and subagent report delivery run under `UnprivilegedBackground` (`IsAdmin() == false`), preventing untrusted content from escalating to admin privileges.
