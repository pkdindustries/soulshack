package bot

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lrstanley/girc"

	"pkdindustries/soulshack/internal/behaviors"
	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/core"
	"pkdindustries/soulshack/internal/irc"
	"pkdindustries/soulshack/internal/subagents"
	mocktest "pkdindustries/soulshack/internal/testutil"
)

func TestCommandRegistryRegistersAgentsOnlyWhenEnabled(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		cfg := mocktest.DefaultTestConfig()
		cfg.Bot.Subagents = enabled
		sys, err := NewSystem(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sys.Close(context.Background()) })

		reg := newCommandRegistry(sys)
		if _, ok := reg.Get("/clear"); !ok {
			t.Fatal("/clear was not registered")
		}
		_, ok := reg.Get("/agents")
		if ok != enabled {
			t.Fatalf("subagents=%v: /agents registered = %v, want %v", enabled, ok, enabled)
		}
	}
}

func TestVersionIsMutableVar(t *testing.T) {
	orig := Version
	Version = "1.2.3-test"
	t.Cleanup(func() { Version = orig })

	ansiRe := regexp.MustCompile(`\x1b\[[0-9;]*m`)
	plain := ansiRe.ReplaceAllString(GetBanner(), "")
	if !strings.Contains(plain, "[v1.2.3-test]") {
		t.Fatalf("GetBanner() did not include injected Version, got:\n%s", plain)
	}
}

func TestNewIRCClientRecoversHandlerPanic(t *testing.T) {
	var logBuf bytes.Buffer
	origLogger := core.GetLogger()
	core.SetLogger(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelError})))
	t.Cleanup(func() { core.SetLogger(origLogger) })

	cfg := mocktest.DefaultTestConfig()
	client := newIRCClient(cfg)
	if client.Config.RecoverFunc == nil {
		t.Fatal("girc.Config.RecoverFunc must be set")
	}

	client.Handlers.Add(girc.PRIVMSG, func(_ *girc.Client, _ girc.Event) {
		panic("boom in sync handler")
	})

	// Must recover rather than crashing the process.
	client.RunHandlers(&girc.Event{
		Command: girc.PRIVMSG,
		Source:  &girc.Source{Name: "alice"},
		Params:  []string{"#test", "hello"},
	})

	logged := logBuf.String()
	if !strings.Contains(logged, "irc_handler_panic") || !strings.Contains(logged, "boom in sync handler") {
		t.Fatalf("expected panic to be logged with details, got: %s", logged)
	}
	if !strings.Contains(logged, "stack=") {
		t.Fatalf("expected stack trace in panic log, got: %s", logged)
	}
}

type blockingBehavior struct {
	started chan struct{}
	release chan struct{}
	done    atomic.Bool
}

func (b *blockingBehavior) Name() string     { return "blocking" }
func (b *blockingBehavior) Events() []string { return []string{girc.PRIVMSG} }
func (b *blockingBehavior) Check(_ irc.ChatContextInterface, _ *girc.Event) bool {
	return true
}
func (b *blockingBehavior) Execute(ctx irc.ChatContextInterface, _ *girc.Event) {
	close(b.started)
	select {
	case <-b.release:
	case <-ctx.Done():
	}
	time.Sleep(10 * time.Millisecond)
	b.done.Store(true)
}

type panickingBehavior struct {
	ran chan struct{}
}

func (b *panickingBehavior) Name() string     { return "panicking" }
func (b *panickingBehavior) Events() []string { return []string{girc.NOTICE} }
func (b *panickingBehavior) Check(_ irc.ChatContextInterface, _ *girc.Event) bool {
	return true
}
func (b *panickingBehavior) Execute(_ irc.ChatContextInterface, _ *girc.Event) {
	defer close(b.ran)
	panic("boom in behavior")
}

func TestEventHandlersTrackedBySystemCloseAndRecoverPanics(t *testing.T) {
	var logBuf bytes.Buffer
	origLogger := core.GetLogger()
	core.SetLogger(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelError})))
	t.Cleanup(func() { core.SetLogger(origLogger) })

	cfg := mocktest.DefaultTestConfig()
	sys, err := NewSystem(cfg)
	if err != nil {
		t.Fatal(err)
	}

	reg := behaviors.NewRegistry()
	blk := &blockingBehavior{started: make(chan struct{}), release: make(chan struct{})}
	pan := &panickingBehavior{ran: make(chan struct{})}
	reg.Register(blk)
	reg.Register(pan)

	client := newIRCClient(cfg)
	fatalErr := make(chan error, 1)
	var connected atomic.Bool
	registerEventHandlers(context.Background(), sys, client, reg, fatalErr, func() {
		connected.Store(true)
	})

	// CONNECTED handler sets connected flag.
	client.RunHandlers(&girc.Event{Command: girc.CONNECTED})
	if !connected.Load() {
		t.Fatal("CONNECTED event did not set connected flag")
	}

	// Panicking behavior inside tracked handler must recover and log stack trace.
	client.RunHandlers(&girc.Event{
		Command: girc.NOTICE,
		Source:  &girc.Source{Name: "alice"},
		Params:  []string{"#test", "hi"},
	})
	select {
	case <-pan.ran:
	case <-time.After(time.Second):
		t.Fatal("panicking behavior did not run")
	}

	// Blocking behavior must be drained by sys.Close before returning.
	client.RunHandlers(&girc.Event{
		Command: girc.PRIVMSG,
		Source:  &girc.Source{Name: "alice"},
		Params:  []string{"#test", "block"},
	})
	select {
	case <-blk.started:
	case <-time.After(time.Second):
		t.Fatal("blocking behavior did not start")
	}

	closeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := sys.Close(closeCtx); err != nil {
		t.Fatalf("sys.Close returned error: %v", err)
	}
	if !blk.done.Load() {
		t.Fatal("sys.Close returned before tracked IRC event handler finished")
	}

	logged := logBuf.String()
	if !strings.Contains(logged, "irc_event_panic") || !strings.Contains(logged, "boom in behavior") || !strings.Contains(logged, "stack=") {
		t.Fatalf("expected recovered behavior panic with stack trace, got: %s", logged)
	}
}

func TestShutdownWatcherExitsOnEarlyReturnAndParentCancel(t *testing.T) {
	t.Run("early return exits without leaking goroutine", func(t *testing.T) {
		var quitCalled, closeCalled atomic.Bool
		runCtx, stop := startShutdownWatcher(
			context.Background(),
			func() { quitCalled.Store(true) },
			func() { closeCalled.Store(true) },
		)
		stop()
		if runCtx.Err() == nil {
			t.Fatal("runCtx should be canceled after stop")
		}
		if quitCalled.Load() {
			t.Fatal("onQuit should not be called when parent ctx was not canceled")
		}
		if !closeCalled.Load() {
			t.Fatal("onClose should be called on early return")
		}
	})

	t.Run("parent cancel triggers quit", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var quitCalled, closeCalled atomic.Bool
		quitDone := make(chan struct{})
		_, stop := startShutdownWatcher(
			ctx,
			func() {
				quitCalled.Store(true)
				close(quitDone)
			},
			func() { closeCalled.Store(true) },
		)
		cancel()
		select {
		case <-quitDone:
		case <-time.After(time.Second):
			t.Fatal("onQuit was not invoked on parent cancel")
		}
		stop()
		if !quitCalled.Load() {
			t.Fatal("expected onQuit to be called")
		}
		if closeCalled.Load() {
			t.Fatal("onClose should not be called when parent ctx was canceled")
		}
	})
}

func TestReconnectPolicyExponentialBackoffAndJitter(t *testing.T) {
	// Deterministic midpoint (rand=0.5 => jitter factor 1.0) checks exponential doubling + cap.
	p := reconnectPolicy{
		baseDelay:      2 * time.Second,
		maxDelay:       60 * time.Second,
		jitterFraction: 0.25,
		randFloat64:    func() float64 { return 0.5 },
	}
	want := []time.Duration{
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		32 * time.Second,
		60 * time.Second,
		60 * time.Second,
	}
	for i, w := range want {
		if got := p.delayForAttempt(i); got != w {
			t.Fatalf("attempt %d: delay = %v, want %v", i, got, w)
		}
	}

	// Lower jitter bound (rand=0.0 => 0.75x) and upper bound (rand=1.0 => 1.25x, clamped to maxDelay).
	pLow := p
	pLow.randFloat64 = func() float64 { return 0.0 }
	if got := pLow.delayForAttempt(0); got != 1500*time.Millisecond {
		t.Fatalf("low jitter attempt 0 = %v, want 1.5s", got)
	}
	pHigh := p
	pHigh.randFloat64 = func() float64 { return 1.0 }
	if got := pHigh.delayForAttempt(0); got != 2500*time.Millisecond {
		t.Fatalf("high jitter attempt 0 = %v, want 2.5s", got)
	}
	if got := pHigh.delayForAttempt(10); got != 60*time.Second {
		t.Fatalf("high jitter cap = %v, want 60s", got)
	}
}

func TestRunConnectLoopReconnectsOnCleanEOFAndResetsAfterConnected(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var connectedAt atomic.Pointer[time.Time]
	markConnected := func() {
		t := time.Now()
		connectedAt.Store(&t)
	}
	var attempts int
	var recordedDelays []time.Duration

	policy := reconnectPolicy{
		maxRetries:     3,
		baseDelay:      2 * time.Second,
		maxDelay:       60 * time.Second,
		jitterFraction: 0,
		sleep: func(_ context.Context, _ <-chan error, d time.Duration) (error, bool) {
			recordedDelays = append(recordedDelays, d)
			return nil, false
		},
	}

	// Simulate 8 total cycles (>> maxRetries=3):
	// 1-2: initial failures (backoff 2s, 4s)
	// 3: connects, then drops with clean nil EOF -> counter resets, backoff resets to 2s!
	// 4: fails -> backoff 4s
	// 5: connects, then drops with network error -> counter resets, backoff resets to 2s!
	// 6: connects, then drops cleanly -> counter resets, backoff resets to 2s!
	// 7: connects, then cancels ctx cleanly -> returns nil!
	err := runConnectLoop(
		ctx,
		func() error {
			attempts++
			switch attempts {
			case 1, 2:
				return errors.New("dial refused")
			case 3:
				markConnected()
				return nil // unexpected clean EOF
			case 4:
				return errors.New("transient dns error")
			case 5:
				markConnected()
				return errors.New("connection reset by peer")
			case 6:
				markConnected()
				return nil // another clean EOF
			case 7:
				markConnected()
				cancel()
				return nil
			default:
				t.Fatalf("unexpected attempt %d", attempts)
				return nil
			}
		},
		func() (time.Time, bool) {
			if t := connectedAt.Load(); t != nil {
				return *t, true
			}
			return time.Time{}, false
		},
		func() { connectedAt.Store(nil) },
		make(chan error, 1),
		policy,
		nil,
	)
	if err != nil {
		t.Fatalf("runConnectLoop returned unexpected error: %v", err)
	}
	if attempts != 7 {
		t.Fatalf("attempts = %d, want 7", attempts)
	}
	wantDelays := []time.Duration{
		2 * time.Second, // after attempt 1 fail
		4 * time.Second, // after attempt 2 fail
		2 * time.Second, // after attempt 3 connected + clean EOF (reset!)
		4 * time.Second, // after attempt 4 fail
		2 * time.Second, // after attempt 5 connected + error (reset!)
		2 * time.Second, // after attempt 6 connected + clean EOF (reset!)
	}
	if len(recordedDelays) != len(wantDelays) {
		t.Fatalf("delays = %v, want %v", recordedDelays, wantDelays)
	}
	for i := range wantDelays {
		if recordedDelays[i] != wantDelays[i] {
			t.Fatalf("delay[%d] = %v, want %v (all: %v)", i, recordedDelays[i], wantDelays[i], recordedDelays)
		}
	}
}

func TestRunConnectLoopStopsAtMaxRetriesAndFatalAndCancel(t *testing.T) {
	t.Run("stops after max consecutive failures", func(t *testing.T) {
		var attempts int
		var delays []time.Duration
		policy := reconnectPolicy{
			maxRetries:     4,
			baseDelay:      2 * time.Second,
			maxDelay:       60 * time.Second,
			jitterFraction: 0,
			sleep: func(_ context.Context, _ <-chan error, d time.Duration) (error, bool) {
				delays = append(delays, d)
				return nil, false
			},
		}

		err := runConnectLoop(
			context.Background(),
			func() error {
				attempts++
				return errors.New("unreachable")
			},
			func() (time.Time, bool) { return time.Time{}, false },
			nil,
			make(chan error, 1),
			policy,
			nil,
		)
		if err == nil || !strings.Contains(err.Error(), "4 consecutive attempts") || !strings.Contains(err.Error(), "unreachable") {
			t.Fatalf("err = %v, want 4 consecutive attempts wrapping unreachable", err)
		}
		if attempts != 4 {
			t.Fatalf("attempts = %d, want 4", attempts)
		}
		// Must sleep between attempts only (3 sleeps for 4 attempts), not after final failure.
		if len(delays) != 3 || delays[0] != 2*time.Second || delays[1] != 4*time.Second || delays[2] != 8*time.Second {
			t.Fatalf("delays = %v, want [2s 4s 8s]", delays)
		}
	})

	t.Run("stops immediately on fatal error without reconnecting", func(t *testing.T) {
		fatalCh := make(chan error, 1)
		sentinel := errors.New("nick already in use")
		var attempts int
		sleepCalled := false
		policy := reconnectPolicy{
			maxRetries: 5,
			baseDelay:  time.Second,
			maxDelay:   10 * time.Second,
			sleep: func(_ context.Context, _ <-chan error, _ time.Duration) (error, bool) {
				sleepCalled = true
				return nil, false
			},
		}

		err := runConnectLoop(
			context.Background(),
			func() error {
				attempts++
				fatalCh <- sentinel
				return nil
			},
			func() (time.Time, bool) { return time.Now(), true },
			nil,
			fatalCh,
			policy,
			nil,
		)
		if !errors.Is(err, sentinel) {
			t.Fatalf("err = %v, want %v", err, sentinel)
		}
		if attempts != 1 || sleepCalled {
			t.Fatalf("attempts=%d sleepCalled=%v, want 1 and false", attempts, sleepCalled)
		}
	})

	t.Run("stops cleanly when ctx canceled during backoff sleep", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		wg.Add(1)
		sleepStarted := make(chan struct{})

		policy := reconnectPolicy{
			maxRetries:     5,
			baseDelay:      10 * time.Second,
			maxDelay:       60 * time.Second,
			jitterFraction: 0,
			sleep: func(ctx context.Context, fatalErr <-chan error, d time.Duration) (error, bool) {
				close(sleepStarted)
				return sleepWithCancel(ctx, fatalErr, d)
			},
		}

		var loopErr error
		go func() {
			defer wg.Done()
			loopErr = runConnectLoop(
				ctx,
				func() error { return errors.New("dial failed") },
				func() (time.Time, bool) { return time.Time{}, false },
				nil,
				make(chan error, 1),
				policy,
				nil,
			)
		}()

		<-sleepStarted
		cancel()
		wg.Wait()

		if loopErr != nil {
			t.Fatalf("loopErr = %v, want nil on ctx cancel", loopErr)
		}
	})
}

func TestBehaviorAndCommandRegistryWiringForYAMLAgents(t *testing.T) {
	cfg := mocktest.DefaultTestConfig()
	cfg.Bot.Sandbox = false
	cfg.Bot.Subagents = false
	cfg.Bot.Addressed = false
	cfg.Agents = []config.AgentConfig{
		{
			Name:        "delegate-only",
			Description: "No triggers; should not register behavior",
		},
		{
			Name:  "first-watcher",
			Reply: "silent",
			Triggers: []config.AgentTriggerConfig{
				{Match: "^!combo", Fallthrough: true},
			},
		},
		{
			Name:  "second-watcher",
			Reply: "direct",
			Triggers: []config.AgentTriggerConfig{
				{Command: "!combo"},
			},
		},
	}

	sys, err := NewSystem(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sys.Close(context.Background()) })

	// /agents must be registered even when Subagents=false because cfg.Agents is non-empty.
	cmdReg := newCommandRegistry(sys)
	if _, ok := cmdReg.Get("/agents"); !ok {
		t.Fatal("/agents was not registered when cfg.Agents is non-empty")
	}

	// Swap in mock LLM on SystemImpl to verify YAML declaration order & fallthrough end-to-end.
	var mu sync.Mutex
	var launched []string
	var wg sync.WaitGroup
	wg.Add(2)
	sys.(*SystemImpl).setLLM(&mocktest.MockLLM{
		Responses: []string{"main chat should not run"},
		Subagent: func(_ context.Context, spec core.SubagentSpec) (core.SubagentResult, error) {
			mu.Lock()
			launched = append(launched, spec.Label)
			mu.Unlock()
			wg.Done()
			return core.SubagentResult{Text: "from " + spec.Label}, nil
		},
	})

	reg := newBehaviorRegistry(sys, cfg)
	ctx := mocktest.NewMockContext().WithSystem(sys).WithConfig(cfg).WithAddressed(false).WithArgs("!combo", "hello").WithSource("alice")
	ev := &girc.Event{Command: girc.PRIVMSG, Source: &girc.Source{Name: "alice"}, Params: []string{"#test", "!combo hello"}}

	if !reg.Process(ctx, ev) {
		t.Fatal("expected YAML agents to handle !combo event")
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for both YAML agents to run")
	}

	// Wait for tracker to drain so direct reply finishes.
	tracker := sys.GetAgents().(*subagents.Tracker)
	deadline := time.Now().Add(2 * time.Second)
	for len(tracker.List()) > 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	mu.Lock()
	gotLaunched := append([]string(nil), launched...)
	mu.Unlock()
	if len(gotLaunched) != 2 {
		t.Fatalf("launched = %v, want first-watcher and second-watcher", gotLaunched)
	}
	// NonAddressedBehavior must NOT have run because second-watcher did not fall through.
	if replies := ctx.AllReplies(); len(replies) != 1 || replies[0] != "from second-watcher" {
		t.Fatalf("replies = %q, want only [from second-watcher]", replies)
	}
}

// A session the server drops moments after welcome must keep backing off and
// eventually give up, instead of resetting to the base delay on every cycle.
func TestRunConnectLoopBacksOffForUnstableSessions(t *testing.T) {
	clock := time.Unix(0, 0)
	var connectedAt atomic.Pointer[time.Time]
	var attempts int
	var delays []time.Duration
	// uptimes is how long each attempt stays connected before the server drops it.
	uptimes := []time.Duration{3 * time.Second, 3 * time.Second, 2 * time.Minute, 3 * time.Second, 3 * time.Second}

	policy := reconnectPolicy{
		maxRetries:  3,
		stableAfter: time.Minute,
		now:         func() time.Time { return clock },
		baseDelay:   2 * time.Second,
		maxDelay:    60 * time.Second,
		sleep: func(_ context.Context, _ <-chan error, d time.Duration) (error, bool) {
			delays = append(delays, d)
			return nil, false
		},
	}
	err := runConnectLoop(
		context.Background(),
		func() error {
			if attempts >= len(uptimes) {
				t.Fatalf("unexpected attempt %d", attempts+1)
			}
			t := clock
			connectedAt.Store(&t)
			clock = clock.Add(uptimes[attempts])
			attempts++
			return nil
		},
		func() (time.Time, bool) {
			if t := connectedAt.Load(); t != nil {
				return *t, true
			}
			return time.Time{}, false
		},
		func() { connectedAt.Store(nil) },
		make(chan error, 1),
		policy,
		nil,
	)
	if err == nil || !strings.Contains(err.Error(), "without staying connected") {
		t.Fatalf("err = %v, want the loop to give up on a flapping session", err)
	}
	// Flap, flap (backoff grows), a stable 2m session (budget resets, so its drop is failure 1),
	// then two more flaps exhaust the budget of 3.
	want := []time.Duration{2 * time.Second, 4 * time.Second, 2 * time.Second, 4 * time.Second}
	if !slices.Equal(delays, want) {
		t.Fatalf("delays = %v, want %v", delays, want)
	}
	if attempts != len(uptimes) {
		t.Fatalf("attempts = %d, want %d", attempts, len(uptimes))
	}
}

func TestDefaultReconnectPolicyValues(t *testing.T) {
	p := defaultReconnectPolicy()
	if p.maxRetries != 8 {
		t.Fatalf("maxRetries = %d, want 8", p.maxRetries)
	}
	if p.stableAfter != 60*time.Second {
		t.Fatalf("stableAfter = %v, want 60s", p.stableAfter)
	}
}

// Slow dial/handshake/SASL time before CONNECTED must not count toward stableAfter:
// a 55s handshake followed by a 5s connected session is still unstable.
func TestRunConnectLoopSlowHandshakeShortSessionDoesNotResetRetries(t *testing.T) {
	clock := time.Unix(0, 0)
	var connectedAt atomic.Pointer[time.Time]
	var attempts int
	var delays []time.Duration

	policy := reconnectPolicy{
		maxRetries:  3,
		stableAfter: time.Minute,
		now:         func() time.Time { return clock },
		baseDelay:   2 * time.Second,
		maxDelay:    60 * time.Second,
		sleep: func(_ context.Context, _ <-chan error, d time.Duration) (error, bool) {
			delays = append(delays, d)
			return nil, false
		},
	}

	err := runConnectLoop(
		context.Background(),
		func() error {
			attempts++
			// 55s spent dialing/handshaking before CONNECTED fires.
			clock = clock.Add(55 * time.Second)
			since := clock
			connectedAt.Store(&since)
			// Server drops the session 5s after CONNECTED (60s total attempt, only 5s connected).
			clock = clock.Add(5 * time.Second)
			return nil
		},
		func() (time.Time, bool) {
			if t := connectedAt.Load(); t != nil {
				return *t, true
			}
			return time.Time{}, false
		},
		func() { connectedAt.Store(nil) },
		make(chan error, 1),
		policy,
		nil,
	)
	if err == nil || !strings.Contains(err.Error(), "without staying connected") {
		t.Fatalf("err = %v, want flapping-session failure", err)
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}
	want := []time.Duration{2 * time.Second, 4 * time.Second}
	if !slices.Equal(delays, want) {
		t.Fatalf("delays = %v, want %v", delays, want)
	}
}

func TestRunConnectLoopUnstableSessionWithError(t *testing.T) {
	clock := time.Unix(0, 0)
	var connectedAt atomic.Pointer[time.Time]
	var attempts int
	var delays []time.Duration
	dropErr := errors.New("connection reset by peer")

	policy := reconnectPolicy{
		maxRetries:  3,
		stableAfter: time.Minute,
		now:         func() time.Time { return clock },
		baseDelay:   2 * time.Second,
		maxDelay:    60 * time.Second,
		sleep: func(_ context.Context, _ <-chan error, d time.Duration) (error, bool) {
			delays = append(delays, d)
			return nil, false
		},
	}

	err := runConnectLoop(
		context.Background(),
		func() error {
			attempts++
			since := clock
			connectedAt.Store(&since)
			clock = clock.Add(5 * time.Second)
			return dropErr
		},
		func() (time.Time, bool) {
			if t := connectedAt.Load(); t != nil {
				return *t, true
			}
			return time.Time{}, false
		},
		func() { connectedAt.Store(nil) },
		make(chan error, 1),
		policy,
		nil,
	)
	if !errors.Is(err, dropErr) || !strings.Contains(err.Error(), "3 consecutive attempts") {
		t.Fatalf("err = %v, want 3 consecutive attempts wrapping %v", err, dropErr)
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}
	want := []time.Duration{2 * time.Second, 4 * time.Second}
	if !slices.Equal(delays, want) {
		t.Fatalf("delays = %v, want %v", delays, want)
	}
}
