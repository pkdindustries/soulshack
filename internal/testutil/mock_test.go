package testutil

import (
	"context"
	"sync"
	"testing"
	"time"

	polly "github.com/alexschlessinger/pollytool/llm"

	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/core"
)

func TestMocksAreRaceFreeUnderConcurrentUse(t *testing.T) {
	sys := NewMockSystem(t)
	model := &MockLLM{Responses: []string{"ok"}}
	sys.SetLLM(model)

	chat := NewMockContext().WithSystem(sys).WithAdmin(true).WithSource("alice")
	unpriv := chat.WithoutAdmin()
	bg, cancel := chat.UnprivilegedBackground(time.Second)
	defer cancel()

	if !chat.IsAdmin() || unpriv.IsAdmin() || bg.IsAdmin() {
		t.Fatalf("unexpected admin flags: chat=%v unpriv=%v bg=%v", chat.IsAdmin(), unpriv.IsAdmin(), bg.IsAdmin())
	}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				chat.Reply("msg")
				unpriv.ReplyAction("act")
				_ = chat.AllReplies()
				_ = chat.AllActions()
				_ = chat.GetConfig()
				_ = bg.GetConversationKey()
				_ = sys.UpdateConfig(func(c *config.Configuration) error {
					c.API.OpenAIKey = "sk-test"
					return nil
				})
				stream := model.ChatCompletionStream(chat.Turn(), &polly.CompletionRequest{Model: "test/model"})
				for range stream.Chunks {
				}
				<-stream.Done
				_ = model.GetLastRequest()
				_, _ = model.RunSubagent(context.Background(), core.SubagentSpec{
					Task:          "work",
					Label:         "worker",
					RestrictTools: true,
				})
				_, _ = model.GetLastSubagentSpec()
			}
		}()
	}
	wg.Wait()

	if spec, ok := model.GetLastSubagentSpec(); !ok || spec.Label != "worker" || !spec.RestrictTools {
		t.Fatalf("unexpected last subagent spec: %+v ok=%v", spec, ok)
	}

	if sys.LLMUpdateCount() == 0 {
		t.Fatal("expected MockSystem to observe API config updates")
	}

	started := make(chan struct{})
	if !sys.Go(func(ctx context.Context) {
		close(started)
		<-ctx.Done()
	}) {
		t.Fatal("MockSystem.Go returned false")
	}
	<-started
	if err := sys.Close(context.Background()); err != nil {
		t.Fatalf("MockSystem.Close failed: %v", err)
	}
	if _, ok := core.ChatFromContext(unpriv); !ok {
		t.Fatal("ChatFromContext failed on unprivileged mock")
	}
}
