package bot

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lrstanley/girc"

	"pkdindustries/soulshack/internal/behaviors"
	"pkdindustries/soulshack/internal/commands"
	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/core"
	"pkdindustries/soulshack/internal/irc"
	"pkdindustries/soulshack/internal/subagents"
)

const (
	// defaultMaxRetries allows the full backoff ladder (2s, 4s, 8s, 16s, 32s, 60s, 60s):
	// about three minutes of outage before the process gives up.
	defaultMaxRetries = 8
	// defaultStableUptime is how long a session must last before it counts as a
	// recovery that resets the retry budget and backoff.
	defaultStableUptime   = 60 * time.Second
	defaultRetryBaseDelay = 2 * time.Second
	defaultRetryMaxDelay  = 60 * time.Second
	defaultRetryJitter    = 0.25
	defaultShutdownWait   = 10 * time.Second
)

type reconnectPolicy struct {
	maxRetries int
	// stableAfter is the minimum time a session must remain connected after reaching
	// CONNECTED to reset the retry budget. Zero resets on any connection.
	stableAfter    time.Duration
	now            func() time.Time
	baseDelay      time.Duration
	maxDelay       time.Duration
	jitterFraction float64
	randFloat64    func() float64
	sleep          func(ctx context.Context, fatalErr <-chan error, d time.Duration) (error, bool)
}

func defaultReconnectPolicy() reconnectPolicy {
	return reconnectPolicy{
		maxRetries:     defaultMaxRetries,
		stableAfter:    defaultStableUptime,
		now:            time.Now,
		baseDelay:      defaultRetryBaseDelay,
		maxDelay:       defaultRetryMaxDelay,
		jitterFraction: defaultRetryJitter,
		randFloat64:    rand.Float64,
		sleep:          sleepWithCancel,
	}
}

func (p reconnectPolicy) delayForAttempt(attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	base := p.baseDelay
	if base <= 0 {
		base = defaultRetryBaseDelay
	}
	maxDelay := p.maxDelay
	if maxDelay <= 0 {
		maxDelay = defaultRetryMaxDelay
	}
	if maxDelay < base {
		maxDelay = base
	}

	delay := base
	for range attempt {
		if delay >= maxDelay/2 {
			delay = maxDelay
			break
		}
		delay *= 2
	}

	jitter := p.jitterFraction
	if jitter > 0 {
		rng := p.randFloat64
		if rng == nil {
			rng = rand.Float64
		}
		// Scale delay by [1 - jitter, 1 + jitter], clamped to [0, maxDelay].
		factor := 1.0 + (rng()*2.0-1.0)*jitter
		if factor < 0 {
			factor = 0
		}
		jittered := time.Duration(float64(delay) * factor)
		if jittered > maxDelay {
			jittered = maxDelay
		}
		delay = jittered
	}
	return delay
}

// sleepWithCancel waits for d unless ctx is canceled or fatalErr fires.
// Returns (fatalErr, true) if stopped early, or (nil, false) when the timer fires.
func sleepWithCancel(ctx context.Context, fatalErr <-chan error, d time.Duration) (error, bool) {
	if d <= 0 {
		select {
		case <-ctx.Done():
			return nil, true
		case fErr := <-fatalErr:
			return fErr, true
		default:
			return nil, false
		}
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, true
	case fErr := <-fatalErr:
		return fErr, true
	case <-timer.C:
		return nil, false
	}
}

// Run starts the IRC bot with the given configuration.
func Run(ctx context.Context, cfg *config.Configuration) error {
	level := cfg.Bot.LogLevel
	if cfg.Bot.Verbose {
		level = "debug"
	}
	initLogger(level, cfg.Bot.LogFormat)

	sys, err := NewSystem(cfg)
	if err != nil {
		return err
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), defaultShutdownWait)
		defer cancel()
		if err := sys.Close(shutdownCtx); err != nil {
			slog.Error("system_close_failed", "error", err)
		}
	}()

	behaviorRegistry := newBehaviorRegistry(sys, sys.GetConfig())
	ircClient := newIRCClient(cfg)

	return runWithIRCClient(ctx, sys, ircClient, behaviorRegistry, defaultReconnectPolicy())
}

func newIRCClient(cfg *config.Configuration) *girc.Client {
	ircClient := girc.New(girc.Config{
		Server:    cfg.Server.Server,
		Port:      cfg.Server.Port,
		Nick:      cfg.Server.Nick,
		User:      "soulshack",
		Name:      "soulshack",
		SSL:       cfg.Server.SSL,
		TLSConfig: &tls.Config{InsecureSkipVerify: cfg.Server.TLSInsecure},
		HandleNickCollide: func(oldNick string) string {
			return "" // Don't auto-retry, we handle it via ERR_NICKNAMEINUSE
		},
		RecoverFunc: logIRCHandlerPanic,
	})

	if cfg.Server.SASLNick != "" && cfg.Server.SASLPass != "" {
		ircClient.Config.SASL = &girc.SASLPlain{
			User: cfg.Server.SASLNick,
			Pass: cfg.Server.SASLPass,
		}
	}

	return ircClient
}

func newBehaviorRegistry(sys core.System, cfg *config.Configuration) *behaviors.Registry {
	cmdRegistry := newCommandRegistry(sys)

	// Order matters: lifecycle, configured YAML agents, built-in join greeting, chat fallback.
	behaviorRegistry := behaviors.NewRegistry()
	// Lifecycle behaviors
	behaviorRegistry.Register(&behaviors.ConnectedBehavior{})
	behaviorRegistry.Register(&behaviors.NickErrorBehavior{})
	behaviorRegistry.Register(&behaviors.ChannelErrorBehavior{})
	// Configured YAML trigger agents (in YAML declaration order)
	if cfg != nil && len(cfg.Agents) > 0 {
		tracker, _ := sys.GetAgents().(*subagents.Tracker)
		for _, agent := range cfg.Agents {
			if len(agent.Triggers) == 0 {
				continue
			}
			ab, err := behaviors.NewAgentBehavior(agent, tracker)
			if err != nil {
				slog.Error("agent_behavior_init_failed", "agent", agent.Name, "error", err)
				continue
			}
			behaviorRegistry.Register(ab)
		}
	}
	// Reactive behaviors
	// BotNick serves as startup fallback; live nick comes from the IRC client when available.
	behaviorRegistry.Register(&behaviors.JoinBehavior{BotNick: cfg.Server.Nick})
	behaviorRegistry.Register(&behaviors.AddressedBehavior{CmdRegistry: cmdRegistry})
	behaviorRegistry.Register(&behaviors.NonAddressedBehavior{CmdRegistry: cmdRegistry})
	return behaviorRegistry
}

func logIRCHandlerPanic(_ *girc.Client, e *girc.HandlerError) {
	if e == nil {
		return
	}
	slog.Error("irc_handler_panic",
		"event", e.Event.Command,
		"handler_id", e.ID,
		"file", e.File,
		"line", e.Line,
		"func", e.Func,
		"panic", e.Panic,
		"stack", string(e.Stack),
	)
}

func recoverEventPanic(event string) {
	if r := recover(); r != nil {
		slog.Error("irc_event_panic",
			"event", event,
			"panic", r,
			"stack", string(debug.Stack()),
		)
	}
}

// registerEventHandlers wires girc event dispatch so every active handler is tracked by
// sys.Go (and therefore drained by sys.Close) and protected against panics.
func registerEventHandlers(
	runCtx context.Context,
	sys core.System,
	ircClient *girc.Client,
	behaviorRegistry *behaviors.Registry,
	fatalErr chan<- error,
	onConnected func(),
) {
	if onConnected != nil {
		ircClient.Handlers.Add(girc.CONNECTED, func(_ *girc.Client, _ girc.Event) {
			onConnected()
		})
	}

	// Use synchronous Add to dispatch into sys.Go so sys.wg is incremented before
	// girc's RunHandlers returns, eliminating any drain race with sys.Close.
	ircClient.Handlers.Add(girc.ALL_EVENTS, func(client *girc.Client, e girc.Event) {
		if !behaviorRegistry.Handles(e.Command) {
			return
		}
		ev := e
		if !sys.Go(func(sysCtx context.Context) {
			defer recoverEventPanic(ev.Command)
			handlerCtx, cancelHandler := context.WithCancel(runCtx)
			defer cancelHandler()
			stop := context.AfterFunc(sysCtx, cancelHandler)
			defer stop()

			// Background work (subagents, YAML agents) derives from runCtx so it
			// outlives this handler; only the event's own turn is bound to handlerCtx.
			chatCtx, cancel := irc.NewEventChatContext(handlerCtx, runCtx, sys, client, &ev, fatalErr)
			defer cancel()
			behaviorRegistry.Process(chatCtx, &ev)
		}) {
			slog.Debug("irc_event_dropped_closing", "event", ev.Command)
		}
	})
}

// startShutdownWatcher returns a child context of ctx and a stop function that cancels it
// and waits for the watcher goroutine to exit, ensuring the watcher never leaks on early return.
func startShutdownWatcher(ctx context.Context, onQuit, onClose func()) (context.Context, func()) {
	runCtx, cancelRun := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-runCtx.Done()
		if ctx.Err() != nil {
			if onQuit != nil {
				onQuit()
			}
			slog.Info("irc_client_closed")
		} else if onClose != nil {
			onClose()
		}
	}()
	return runCtx, func() {
		cancelRun()
		wg.Wait()
	}
}

func runWithIRCClient(
	ctx context.Context,
	sys core.System,
	ircClient *girc.Client,
	behaviorRegistry *behaviors.Registry,
	policy reconnectPolicy,
) error {
	// Channel for fatal IRC errors (nick taken, channel join failures)
	fatalErr := make(chan error, 1)
	nowFn := policy.now
	if nowFn == nil {
		nowFn = time.Now
	}
	var connectedAt atomic.Pointer[time.Time]

	runCtx, stopWatcher := startShutdownWatcher(
		ctx,
		func() { ircClient.Quit("Shutting down...") },
		ircClient.Close,
	)
	defer stopWatcher()

	registerEventHandlers(runCtx, sys, ircClient, behaviorRegistry, fatalErr, func() {
		t := nowFn()
		connectedAt.CompareAndSwap(nil, &t)
	})

	logFields := []any{
		"server", ircClient.Config.Server,
		"port", ircClient.Config.Port,
		"tls", ircClient.Config.SSL,
		"sasl", ircClient.Config.SASL != nil,
	}

	return runConnectLoop(
		ctx,
		ircClient.Connect,
		func() (time.Time, bool) {
			if t := connectedAt.Load(); t != nil {
				return *t, true
			}
			return time.Time{}, false
		},
		func() { connectedAt.Store(nil) },
		fatalErr,
		policy,
		logFields,
	)
}

// runConnectLoop manages IRC connection attempts with exponential backoff + jitter,
// reconnects on unexpected clean disconnects, and resets the retry budget only after a
// connection that reached the CONNECTED state and remained connected for policy.stableAfter.
// A session the server drops moments after welcome therefore backs off like a failed
// connection instead of reconnecting at the base delay forever.
func runConnectLoop(
	ctx context.Context,
	connect func() error,
	connectedAt func() (time.Time, bool),
	resetConnected func(),
	fatalErr <-chan error,
	policy reconnectPolicy,
	logFields []any,
) error {
	sleepFn := policy.sleep
	if sleepFn == nil {
		sleepFn = sleepWithCancel
	}

	nowFn := policy.now
	if nowFn == nil {
		nowFn = time.Now
	}

	consecutiveFailures := 0
	for {
		if ctx.Err() != nil {
			return nil
		}
		select {
		case fErr := <-fatalErr:
			return fErr
		default:
		}

		if resetConnected != nil {
			resetConnected()
		}
		slog.Info("server_connecting", logFields...)

		err := connect()

		if ctx.Err() != nil {
			return nil
		}

		select {
		case fErr := <-fatalErr:
			return fErr
		default:
		}

		if connectedAt != nil {
			if since, ok := connectedAt(); ok {
				uptime := nowFn().Sub(since)
				if uptime >= policy.stableAfter {
					consecutiveFailures = 0
				} else {
					slog.Warn("connection_unstable", "uptime", uptime.String(), "stable_after", policy.stableAfter.String())
				}
			}
		}

		if err != nil {
			slog.Error("connection_failed", "error", err)
		} else {
			slog.Warn("connection_closed_unexpectedly")
		}

		consecutiveFailures++
		if policy.maxRetries > 0 && consecutiveFailures >= policy.maxRetries {
			if err != nil {
				return fmt.Errorf("failed to connect after %d consecutive attempts: %w", consecutiveFailures, err)
			}
			return fmt.Errorf("disconnected %d consecutive times without staying connected", consecutiveFailures)
		}

		delay := policy.delayForAttempt(consecutiveFailures - 1)
		slog.Info("connection_retry",
			"delay", delay.String(),
			"attempt", consecutiveFailures,
			"max_attempts", policy.maxRetries,
		)

		if fErr, stopped := sleepFn(ctx, fatalErr, delay); stopped {
			return fErr
		}
	}
}

func newCommandRegistry(sys core.System) *commands.Registry {
	reg := commands.NewRegistry()
	reg.Register(&commands.SetCommand{})
	reg.Register(&commands.GetCommand{})
	reg.Register(commands.NewHelpCommand(reg))
	reg.Register(&commands.VersionCommand{Version: "v" + Version})
	reg.Register(&commands.CompletionCommand{})
	reg.Register(&commands.ToolsCommand{})
	reg.Register(&commands.AdminCommand{})
	reg.Register(&commands.StatsCommand{})
	reg.Register(&commands.ClearCommand{})
	if sys.GetAgents() != nil {
		reg.Register(&commands.AgentsCommand{})
	}
	return reg
}
