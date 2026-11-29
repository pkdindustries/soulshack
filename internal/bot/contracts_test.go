package bot_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pkdindustries/soulshack/internal/bot"
	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/testutil"
)

func TestSystemCloseDrainsTrackedGoroutinesAndRejectsNewWork(t *testing.T) {
	cfg := testutil.DefaultTestConfig()
	cfg.Bot.Sandbox = false
	sys, err := bot.NewSystem(cfg)
	if err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	var finished atomic.Bool
	ok := sys.Go(func(ctx context.Context) {
		close(started)
		<-ctx.Done()
		time.Sleep(15 * time.Millisecond)
		finished.Store(true)
	})
	if !ok {
		t.Fatal("Go returned false before Close")
	}
	<-started

	shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := sys.Close(shutdownCtx); err != nil {
		t.Fatalf("Close returned error: %v", err)
	}
	if !finished.Load() {
		t.Fatal("Close returned before tracked goroutine finished")
	}
	if sys.Go(func(context.Context) { t.Error("Go ran after Close") }) {
		t.Fatal("Go accepted work after Close")
	}
	// Idempotent second Close.
	if err := sys.Close(context.Background()); err != nil {
		t.Fatalf("second Close returned error: %v", err)
	}
}

func TestSystemCloseHonorsTimeout(t *testing.T) {
	cfg := testutil.DefaultTestConfig()
	cfg.Bot.Sandbox = false
	sys, err := bot.NewSystem(cfg)
	if err != nil {
		t.Fatal(err)
	}

	block := make(chan struct{})
	started := make(chan struct{})
	defer close(block)

	sys.Go(func(context.Context) {
		close(started)
		<-block
	})
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	err = sys.Close(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close err = %v, want DeadlineExceeded", err)
	}
}

func TestSystemUpdateConfigSyncsMemoryAndLLMAtomically(t *testing.T) {
	cfg := testutil.DefaultTestConfig()
	cfg.Bot.Sandbox = false
	sys, err := bot.NewSystem(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sys.Close(context.Background()) })

	initialLLM := sys.GetLLM()
	if initialLLM == nil {
		t.Fatal("initial LLM is nil")
	}

	if err := sys.UpdateConfig(func(c *config.Configuration) error {
		c.Session.MaxContext = 8192
		c.Session.TTL = 2 * time.Hour
		c.API.OpenAIKey = "sk-updated"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := sys.GetMemory().Budget(); got != 8192 {
		t.Fatalf("Memory.Budget = %d, want 8192", got)
	}
	if got := sys.GetMemory().TTL(); got != 2*time.Hour {
		t.Fatalf("Memory.TTL = %s, want 2h", got)
	}
	if sys.GetLLM() == initialLLM {
		t.Fatal("LLM client was not rebuilt when APIConfig changed")
	}

	// Concurrent UpdateConfig + GetLLM under -race must never race.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_ = sys.UpdateConfig(func(c *config.Configuration) error {
					c.API.OpenAIKey = fmt.Sprintf("sk-%d-%d", id, j)
					return nil
				})
			}
		}(i)
		go func() {
			defer wg.Done()
			for j := 0; j < 40; j++ {
				if sys.GetLLM() == nil {
					t.Error("GetLLM returned nil during concurrent update")
				}
			}
		}()
	}
	wg.Wait()
}

func TestSystemUpdateConfigOnlyRebuildsLLMOnAPIChange(t *testing.T) {
	cfg := testutil.DefaultTestConfig()
	cfg.Bot.Sandbox = false
	sys, err := bot.NewSystem(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sys.Close(context.Background()) })

	initialLLM := sys.GetLLM()
	if err := sys.UpdateConfig(func(c *config.Configuration) error {
		c.Bot.Admins = append(c.Bot.Admins, "alice!*@example.com")
		c.Bot.Prompt = "updated prompt"
		c.Model.Temperature = 0.2
		c.Session.MaxContext = 16384
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if sys.GetLLM() != initialLLM {
		t.Fatal("LLM client was needlessly rebuilt for non-API config changes")
	}

	if err := sys.UpdateConfig(func(c *config.Configuration) error {
		c.API.OpenAIURL = "https://example.invalid/v1"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if sys.GetLLM() == initialLLM {
		t.Fatal("LLM client was not rebuilt when API config changed")
	}
}

func TestSystemConcurrentToolsGoAndCloseRaceFree(t *testing.T) {
	cfg := testutil.DefaultTestConfig()
	cfg.Bot.Sandbox = false
	sys, err := bot.NewSystem(cfg)
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				_, _ = sys.AddTool("irc__names", nil)
				_, _, _ = sys.RemoveTool("irc__names")
				_ = sys.Go(func(ctx context.Context) {
					select {
					case <-ctx.Done():
					case <-time.After(time.Millisecond):
					}
				})
			}
		}()
	}

	time.Sleep(5 * time.Millisecond)
	closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := sys.Close(closeCtx); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	wg.Wait()

	if _, err := sys.AddTool("irc__names", nil); err == nil {
		t.Fatal("expected AddTool to fail after Close")
	}
}
