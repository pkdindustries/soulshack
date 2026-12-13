package llm

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	polly "github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/tools/sandbox"

	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/core"
	mocktest "pkdindustries/soulshack/internal/testutil"
)

func TestMinContextGrowsWithPromptAndTools(t *testing.T) {
	cfg := mocktest.DefaultTestConfig()
	registry := tools.NewToolRegistry([]tools.Tool{}, tools.WithUnsafeNoSandbox())
	base := MinContext(cfg, registry)
	if base <= messageFloorTokens+polly.MinToolPageTokens {
		t.Fatalf("minimum %d leaves out polly's floor for the prompt and tools", base)
	}

	cfg.Bot.Prompt = strings.Repeat("be terse. ", 400)
	withPrompt := MinContext(cfg, registry)
	if withPrompt <= base {
		t.Fatalf("a longer prompt did not raise the minimum: %d -> %d", base, withPrompt)
	}

	registry.Register(&tools.Func{
		Name: "lookup",
		Desc: strings.Repeat("looks something up. ", 50),
		Run:  func(context.Context, tools.Args) (string, error) { return "", nil },
	})
	if withTool := MinContext(cfg, registry); withTool <= withPrompt {
		t.Fatalf("another tool did not raise the minimum: %d -> %d", withPrompt, withTool)
	}
}

func TestContextFloorMatchesWhatPollyCharges(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	sys.ToolRegistry.Register(&tools.Func{
		Name: "lookup",
		Desc: strings.Repeat("looks something up. ", 20),
		Run:  func(context.Context, tools.Args) (string, error) { return "", nil },
	})
	const prompt = "You are a bot. Be terse."
	client := completionFunc(func(context.Context, *polly.CompletionRequest) messages.ChatMessage {
		return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "ok", StopReason: messages.StopReasonEndTurn}
	})
	agent := CreateAgent(client, sys.ToolRegistry, polly.AgentConfig{ArtifactStore: sys.Conversation(t, "#chan").Artifacts()})
	defer agent.Close()

	question := messages.ChatMessage{Role: messages.MessageRoleUser, Content: "hi"}
	resp, err := agent.Run(context.Background(), &polly.CompletionRequest{
		Messages: []messages.ChatMessage{{Role: messages.MessageRoleSystem, Content: prompt}, question},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	charged := resp.Projection.RequestEstimatedTokens - messages.EstimateMessageTokens(question)
	if floor := contextFloorForRegistry(sys.ToolRegistry, prompt, true, false, ""); abs(charged-floor) > 8 {
		t.Fatalf("polly charges %d for the prompt and tools, contextFloorForRegistry estimates %d", charged, floor)
	}
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

func TestCheckContextBudget(t *testing.T) {
	cfg := mocktest.DefaultTestConfig()
	registry := tools.NewToolRegistry([]tools.Tool{}, tools.WithUnsafeNoSandbox())
	least := MinContext(cfg, registry)

	for budget, ok := range map[int]bool{0: false, least: true, least - 1: false, 1000: false} {
		cfg.Session.MaxContext = budget
		if err := CheckContextBudget(cfg, registry); (err == nil) != ok {
			t.Errorf("maxcontext %d (minimum %d): err = %v", budget, least, err)
		}
	}
}

func TestMessageShare(t *testing.T) {
	const floor = 3000
	least := floor + messageFloorTokens + polly.MinToolPageTokens
	for name, tc := range map[string]struct{ budget, want int }{
		"unlimited":      {0, polly.DefaultInlineToolResultTokens},
		"huge":           {1_000_000, polly.DefaultInlineToolResultTokens},
		"at the minimum": {least, messageFloorTokens},
		"below it":       {least - 500, messageFloorTokens},
		"in between":     {floor + 8000, 4000},
		"just above":     {least + 100, messageFloorTokens + 100},
	} {
		if got := messageShare(tc.budget, floor); got != tc.want {
			t.Errorf("%s: share of a %d budget = %d, want %d", name, tc.budget, got, tc.want)
		}
	}
}

func TestBoundMessageStoresWhatExceedsItsShare(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	store := sys.Conversation(t, "#chan").Artifacts()
	short := messages.ChatMessage{Role: messages.MessageRoleUser, Content: "(nick:alice) hello"}
	long := messages.ChatMessage{Role: messages.MessageRoleUser, Content: "HEAD " + strings.Repeat("report line\n", 3000) + " TAIL"}

	for name, tc := range map[string]struct {
		store   bool
		share   int
		msg     messages.ChatMessage
		bounded bool
	}{
		"short":         {true, 1000, short, false},
		"no store":      {false, 1000, long, false},
		"long":          {true, 1000, long, true},
		"at the floor":  {true, messageFloorTokens, long, true},
		"under ceiling": {true, polly.DefaultInlineToolResultTokens, long, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := store
			if !tc.store {
				s = nil
			}
			got, err := boundMessage(context.Background(), s, tc.msg, tc.share)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.bounded {
				if got.Content != tc.msg.Content || len(got.Parts) != 0 {
					t.Fatal("message changed though it needed no bound")
				}
				return
			}
			if tokens := messages.EstimateMessageTokens(got); tokens > tc.share {
				t.Fatalf("bounded message is %d tokens, over its share of %d", tokens, tc.share)
			}
			if !strings.HasPrefix(got.Content, "HEAD") || !strings.Contains(got.Content, "TAIL") || !strings.Contains(got.Content, "read_artifact") {
				t.Fatalf("bounded message lost its head, tail or receipt: %q", got.Content)
			}
			if len(got.Parts) != 1 || got.Parts[0].Artifact == nil {
				t.Fatalf("bounded message does not refer to its artifact: %+v", got.Parts)
			}
			r, err := store.Open(context.Background(), got.Parts[0].Artifact.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if stored, _ := io.ReadAll(r); string(stored) != tc.msg.Content {
				t.Fatal("the artifact does not hold the whole message")
			}
		})
	}
}

var artifactID = regexp.MustCompile(`sha256:[0-9a-f]{64}`)

// Worst case: overlong history and message, paged back in parallel and serially.
func TestTurnAtMinContextNeverRunsOutOfRoom(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	cfg := sys.GetConfig()
	budget := MinContext(cfg, sys.GetToolRegistry())
	mocktest.SetConfig(t, sys, func(c *config.Configuration) { c.Session.MaxContext = budget })
	sys.Memory.SetBudget(budget)
	ctx := mocktest.NewMockContext().WithSystem(sys)

	calls := 0
	sys.LLM = &PollyLLM{client: completionFunc(func(_ context.Context, req *polly.CompletionRequest) messages.ChatMessage {
		calls++
		// Polly drops tools when the next batch has no room.
		if len(req.Tools) == 0 {
			return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "final answer", StopReason: messages.StopReasonEndTurn}
		}
		call := func(name, args string) messages.ChatMessage {
			return messages.ChatMessage{
				Role: messages.MessageRoleAssistant, StopReason: messages.StopReasonToolUse,
				ToolCalls: []messages.ChatMessageToolCall{{ID: fmt.Sprintf("call%d", calls), Name: name, Arguments: args}},
			}
		}
		switch calls {
		case 1:
			batch := call("read_transcript", `{}`)
			batch.ToolCalls = append(batch.ToolCalls,
				messages.ChatMessageToolCall{ID: "call1b", Name: "read_transcript", Arguments: `{"offset":60}`},
				messages.ChatMessageToolCall{ID: "call1c", Name: "read_transcript", Arguments: `{"offset":120}`},
			)
			return batch
		case 2:
			return call("read_transcript", `{"offset":150}`)
		case 3:
			last := req.Messages[len(req.Messages)-1]
			for i := len(req.Messages) - 1; i >= 0; i-- {
				if req.Messages[i].Role == messages.MessageRoleUser {
					last = req.Messages[i]
					break
				}
			}
			id := artifactID.FindString(last.Content)
			if id == "" {
				t.Errorf("the long message was sent without a receipt: %.200q", last.Content)
			}
			return call("read_artifact", fmt.Sprintf(`{"id":%q}`, id))
		}
		return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "final answer", StopReason: messages.StopReasonEndTurn}
	})}

	core.WithConversation(ctx, "seed", func(turn *core.Turn) {
		for i := range 20 {
			turn.Conversation.Append([]messages.ChatMessage{
				{Role: messages.MessageRoleUser, Content: fmt.Sprintf("(nick:alice) message %d %s", i, strings.Repeat("words ", 400))},
				{Role: messages.MessageRoleAssistant, Content: strings.Repeat("reply ", 200)},
			})
		}
	}, nil)

	var chunks []string
	core.WithConversation(ctx, "complete", func(turn *core.Turn) {
		report := "(agent:research) " + strings.Repeat("finding with a long explanation\n", 4000)
		for chunk := range Complete(turn, report).Chunks {
			chunks = append(chunks, chunk)
		}
		usage, ok := turn.Conversation.Usage()
		if !ok || usage.EstimatedTokens > budget {
			t.Errorf("last request = %+v, recorded=%v, budget %d", usage, ok, budget)
		}
	}, nil)

	if calls < 2 || calls > 5 {
		t.Fatalf("model calls = %d; replies %q", calls, chunks)
	}
	if got := strings.Join(chunks, " "); !strings.Contains(got, "final answer") || strings.Contains(got, "Stopped") || strings.Contains(got, "Error") {
		t.Fatalf("turn did not finish cleanly: %q", got)
	}
}

func TestContextLimitIsReportedAndTheTurnKept(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	sys.Memory.SetBudget(2500)
	// Polly's schemas leave less than this prompt needs.
	mocktest.SetConfig(t, sys, func(c *config.Configuration) { c.Bot.Prompt = strings.Repeat("a", 8000) })
	ctx := mocktest.NewMockContext().WithSystem(sys)
	sys.LLM = &PollyLLM{client: completionFunc(func(context.Context, *polly.CompletionRequest) messages.ChatMessage {
		t.Error("a request over the budget reached the provider")
		return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "unreachable", StopReason: messages.StopReasonEndTurn}
	})}

	var chunks []string
	core.WithConversation(ctx, "complete", func(turn *core.Turn) {
		for chunk := range Complete(turn, "(nick:alice) hello").Chunks {
			chunks = append(chunks, chunk)
		}
	}, nil)

	if got := strings.Join(chunks, " "); !strings.HasPrefix(got, "Stopped: this needs about") {
		t.Fatalf("reply = %q", got)
	}
	core.WithConversation(ctx, "verify", func(turn *core.Turn) {
		history := turn.Conversation.Messages()
		if len(history) != 1 || history[0].Content != "(nick:alice) hello" {
			t.Fatalf("stored transcript = %+v", history)
		}
	}, nil)
}

// windowClient rejects requests over its window with DeepSeek's error text.
type windowClient struct {
	window          int
	calls, rejected int
}

func (c *windowClient) ChatCompletionStream(ctx context.Context, req *polly.CompletionRequest, processor polly.EventStreamProcessor) <-chan *messages.StreamEvent {
	c.calls++
	input := 0
	for _, msg := range req.Messages {
		input += polly.EstimateMessageTokens(msg)
	}
	if input+req.MaxTokens > c.window {
		c.rejected++
		events := make(chan *messages.StreamEvent, 1)
		events <- &messages.StreamEvent{Type: messages.EventTypeError, Error: fmt.Errorf("openai api error 400 (invalid_request_error): This model's maximum context length is %d tokens. However, you requested %d tokens (%d in the messages, %d in the completion).", c.window, input+req.MaxTokens, input, req.MaxTokens)}
		close(events)
		return events
	}
	return completionFunc(func(context.Context, *polly.CompletionRequest) messages.ChatMessage {
		return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "final answer", StopReason: messages.StopReasonEndTurn}
	}).ChatCompletionStream(ctx, req, processor)
}

func TestSmallerModelWindowIsAnsweredWithASmallerRequest(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	sys.Memory.SetBudget(40_000)
	ctx := mocktest.NewMockContext().WithSystem(sys)
	client := &windowClient{window: 6_000}
	sys.LLM = &PollyLLM{client: client}

	core.WithConversation(ctx, "seed", func(turn *core.Turn) {
		for i := range 20 {
			turn.Conversation.Append([]messages.ChatMessage{
				{Role: messages.MessageRoleUser, Content: fmt.Sprintf("(nick:alice) message %d %s", i, strings.Repeat("words ", 400))},
				{Role: messages.MessageRoleAssistant, Content: strings.Repeat("reply ", 200)},
			})
		}
	}, nil)

	var chunks []string
	core.WithConversation(ctx, "complete", func(turn *core.Turn) {
		for chunk := range Complete(turn, "(nick:alice) and now?").Chunks {
			chunks = append(chunks, chunk)
		}
	}, nil)

	if got := strings.Join(chunks, " "); !strings.Contains(got, "final answer") || strings.Contains(got, "Stopped") || strings.Contains(got, "Error") {
		t.Fatalf("reply = %q", got)
	}
	// Rejected request, summary, retry.
	if client.rejected != 1 || client.calls != 3 {
		t.Fatalf("%d requests, %d rejected; want the first rejected, then a summary and one retry", client.calls, client.rejected)
	}
}

func TestTurnThatRunsOutOfIterationsKeepsItsWork(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	sys.ToolRegistry.Register(&tools.Func{
		Name: "lookup",
		Desc: "look something up",
		Run:  func(context.Context, tools.Args) (string, error) { return "found it", nil },
	})
	ctx := mocktest.NewMockContext().WithSystem(sys)
	calls := 0
	sys.LLM = &PollyLLM{client: completionFunc(func(context.Context, *polly.CompletionRequest) messages.ChatMessage {
		calls++
		return messages.ChatMessage{
			Role: messages.MessageRoleAssistant, StopReason: messages.StopReasonToolUse,
			ToolCalls: []messages.ChatMessageToolCall{{ID: fmt.Sprintf("call%d", calls), Name: "lookup", Arguments: `{}`}},
		}
	})}

	core.WithConversation(ctx, "complete", func(turn *core.Turn) {
		for range Complete(turn, "(nick:alice) keep looking").Chunks {
		}
	}, nil)

	core.WithConversation(ctx, "verify", func(turn *core.Turn) {
		results := 0
		for _, msg := range turn.Conversation.Messages() {
			if msg.Role == messages.MessageRoleTool && msg.Content == "found it" {
				results++
			}
		}
		if results != turnMaxIterations {
			t.Fatalf("kept %d of %d tool results", results, turnMaxIterations)
		}
	}, nil)
}

func TestToolLoopAtMinContextIsCompactedIntoRoom(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	sys.ToolRegistry.Register(&tools.Func{
		Name: "lookup",
		Desc: "look something up",
		Run:  func(context.Context, tools.Args) (string, error) { return strings.Repeat("result ", 2000), nil },
	})
	budget := MinContext(sys.GetConfig(), sys.GetToolRegistry())
	sys.Memory.SetBudget(budget)
	ctx := mocktest.NewMockContext().WithSystem(sys)

	calls := 0
	compacted := false
	sys.LLM = &PollyLLM{client: completionFunc(func(_ context.Context, req *polly.CompletionRequest) messages.ChatMessage {
		if isSummaryRequest(req) {
			return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "a summary of the work so far", StopReason: messages.StopReasonEndTurn}
		}
		calls++
		// Answer only after compaction.
		for _, msg := range req.Messages {
			if strings.Contains(msg.Content, "was compacted into the summary below") {
				compacted = true
				return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "final answer", StopReason: messages.StopReasonEndTurn}
			}
		}
		response := messages.ChatMessage{Role: messages.MessageRoleAssistant, StopReason: messages.StopReasonToolUse, Content: strings.Repeat("still working ", 20*calls)}
		for i := range 3 {
			name, args := "lookup", fmt.Sprintf(`{"q":%q}`, strings.Repeat("q", 100*calls))
			if i == 1 {
				name, args = "read_transcript", `{}`
			}
			response.ToolCalls = append(response.ToolCalls, messages.ChatMessageToolCall{ID: fmt.Sprintf("c%d_%d", calls, i), Name: name, Arguments: args})
		}
		return response
	})}

	var chunks []string
	core.WithConversation(ctx, "complete", func(turn *core.Turn) {
		for chunk := range Complete(turn, "(nick:alice) dig into this").Chunks {
			chunks = append(chunks, chunk)
		}
	}, nil)
	got := strings.Join(chunks, " ")
	if !strings.Contains(got, "final answer") || strings.Contains(got, "Stopped") || strings.Contains(got, "Error") {
		t.Fatalf("turn at the minimum (%d tokens) did not answer cleanly after %d model calls: %.300q", budget, calls, got)
	}
	if !compacted {
		t.Fatalf("the loop outgrew the %d-token budget without a summary: %d model calls", budget, calls)
	}
}

type noopSandbox struct{}

func (noopSandbox) Wrap(*exec.Cmd) error { return nil }

func TestContextFloorWithModelAndSandboxMatchesPolly(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	reg := tools.NewToolRegistry([]tools.Tool{
		&tools.Func{
			Name: "lookup",
			Desc: strings.Repeat("looks something up. ", 20),
			Run:  func(context.Context, tools.Args) (string, error) { return "", nil },
		},
	}, tools.WithSandboxFactory(func(sandbox.Config) (sandbox.Sandbox, error) {
		return noopSandbox{}, nil
	}, sandbox.DefaultConfig()))
	defer reg.Close()

	sbCtx, err := reg.SandboxContext()
	if err != nil || sbCtx == "" {
		t.Fatalf("expected non-empty sandbox context from sandboxed registry, got %q (%v)", sbCtx, err)
	}

	const prompt = "You are a bot. Be terse."
	const model = "openai/gpt-4o"
	client := completionFunc(func(context.Context, *polly.CompletionRequest) messages.ChatMessage {
		return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "ok", StopReason: messages.StopReasonEndTurn}
	})
	agent := CreateAgent(client, reg, polly.AgentConfig{ArtifactStore: sys.Conversation(t, "#chan").Artifacts()})
	defer agent.Close()

	question := messages.ChatMessage{Role: messages.MessageRoleUser, Content: "hi"}
	resp, err := agent.Run(context.Background(), &polly.CompletionRequest{
		Model:    model,
		Messages: []messages.ChatMessage{{Role: messages.MessageRoleSystem, Content: prompt}, question},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	plainReg := tools.NewToolRegistry(reg.All())
	defer plainReg.Close()

	charged := resp.Projection.RequestEstimatedTokens - messages.EstimateMessageTokens(question)
	withCtx := contextFloorForRegistry(reg, prompt, true, false, model)
	withoutCtx := contextFloorForRegistry(plainReg, prompt, true, false, "")
	if withCtx <= withoutCtx {
		t.Fatalf("contextFloorForRegistry with model+sandbox (%d) did not exceed plain (%d)", withCtx, withoutCtx)
	}
	if abs(charged-withCtx) > 8 {
		t.Fatalf("polly charges %d with model+sandbox, contextFloorForRegistry estimates %d", charged, withCtx)
	}

	cfg := mocktest.DefaultTestConfig()
	cfg.Model.Model = model
	if MinContext(cfg, reg) <= MinContext(cfg, plainReg) {
		t.Fatalf("MinContext did not grow with sandbox context: sandboxed=%d plain=%d", MinContext(cfg, reg), MinContext(cfg, plainReg))
	}
}

func TestAgentRegistryForTrial(t *testing.T) {
	live := tools.NewToolRegistry([]tools.Tool{
		&tools.Func{Name: "shared", Desc: "live shared"},
		&tools.Func{Name: "overridden", Desc: "live version"},
	}, tools.WithUnsafeNoSandbox())
	defer live.Close()

	candidate := tools.NewToolRegistry([]tools.Tool{
		&tools.Func{Name: "shared", Desc: "live shared"},
		&tools.Func{Name: "overridden", Desc: "live version"},
		&tools.Func{Name: "trial_new", Desc: strings.Repeat("trial tool schema. ", 80)},
	}, tools.WithUnsafeNoSandbox())
	defer candidate.Close()

	priv := live.Derive()
	defer priv.Close()
	privOnly := &tools.Func{Name: "agent_private", Desc: strings.Repeat("private schema. ", 80)}
	privOverride := &tools.Func{Name: "overridden", Desc: "agent private override"}
	priv.Register(privOnly)
	priv.Register(privOverride)

	lookup := func(name string) *tools.ToolRegistry {
		switch name {
		case "private":
			return priv
		case "default":
			return live
		default:
			return nil
		}
	}

	// Fast-path passthrough cases.
	if got := AgentRegistryForTrial(live, live, lookup); got("default") != live {
		t.Fatal("candidate == live should pass through lookup")
	}
	if got := AgentRegistryForTrial(nil, candidate, lookup); got("default") != live {
		t.Fatal("live == nil should pass through lookup")
	}
	if got := AgentRegistryForTrial(live, candidate, nil); got != nil {
		t.Fatal("lookup == nil should return nil")
	}

	trialLookup := AgentRegistryForTrial(live, candidate, lookup)
	if got := trialLookup("default"); got != candidate {
		t.Fatal("agent using live registry should receive candidate")
	}
	if got := trialLookup("missing"); got != candidate {
		t.Fatal("agent with nil lookup should receive candidate")
	}

	merged := trialLookup("private")
	if merged == nil || merged == live || merged == candidate || merged == priv {
		t.Fatal("private agent should receive a fresh merged registry")
	}
	if _, ok := merged.Get("trial_new"); !ok {
		t.Fatal("merged registry missing candidate's trial_new tool")
	}
	if _, ok := merged.Get("agent_private"); !ok {
		t.Fatal("merged registry missing agent's private tool")
	}
	if got, ok := merged.Get("overridden"); !ok || got != privOverride {
		t.Fatalf("merged registry lost private override: got=%v ok=%v", got, ok)
	}
	if _, ok := live.Get("agent_private"); ok {
		t.Fatal("live registry was mutated")
	}

	// MinContextFor reflects both candidate's new tool and the agent's private tool.
	cfg := mocktest.DefaultTestConfig()
	cfg.Agents = []config.AgentConfig{
		{Name: "private", Prompt: strings.Repeat("agent prompt ", 200), Tools: []string{"*"}},
	}
	before := MinContextFor(cfg, live, lookup)
	after := MinContextFor(cfg, candidate, trialLookup)
	if after <= before {
		t.Fatalf("MinContextFor did not grow for trial tool visible to private agent: before=%d after=%d", before, after)
	}
}

func TestRelayAndStorageBounding(t *testing.T) {
	t.Run("CompleteWithoutTools bounds oversized relay and later turn can read_artifact", func(t *testing.T) {
		sys := mocktest.NewMockSystem(t)
		budget := MinContext(sys.GetConfig(), sys.GetToolRegistry()) + 2000
		mocktest.SetConfig(t, sys, func(c *config.Configuration) { c.Session.MaxContext = budget })
		sys.Memory.SetBudget(budget)
		ctx := mocktest.NewMockContext().WithSystem(sys)

		fullReport := "(agent:research) HEAD_MARKER " + strings.Repeat("finding line\n", 3000) + " TAIL_MARKER"
		var relayReqMsg string
		var readArtifactOut string
		turnNum := 0
		sys.LLM = &PollyLLM{client: completionFunc(func(_ context.Context, req *polly.CompletionRequest) messages.ChatMessage {
			if isSummaryRequest(req) {
				return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "summary", StopReason: messages.StopReasonEndTurn}
			}
			turnNum++
			switch turnNum {
			case 1:
				relayReqMsg = req.Messages[len(req.Messages)-1].Content
				return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "relayed summary", StopReason: messages.StopReasonEndTurn}
			case 2:
				id := artifactID.FindString(relayReqMsg)
				if id == "" {
					t.Errorf("relay message missing artifact id: %q", relayReqMsg)
				}
				return messages.ChatMessage{
					Role:       messages.MessageRoleAssistant,
					StopReason: messages.StopReasonToolUse,
					ToolCalls:  []messages.ChatMessageToolCall{{ID: "r1", Name: polly.BuiltinReadArtifact, Arguments: fmt.Sprintf(`{"id":%q}`, id)}},
				}
			default:
				for _, m := range req.Messages {
					if m.Role == messages.MessageRoleTool && m.ToolCallID == "r1" {
						readArtifactOut = m.Content
					}
				}
				return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "read it", StopReason: messages.StopReasonEndTurn}
			}
		})}

		core.WithConversation(ctx, "relay", func(turn *core.Turn) {
			if !Drain(CompleteWithoutTools(turn, fullReport), func(string) {}) {
				t.Fatal("CompleteWithoutTools failed")
			}
		}, nil)
		if !strings.Contains(relayReqMsg, "HEAD_MARKER") || !strings.Contains(relayReqMsg, "TAIL_MARKER") {
			t.Fatalf("bounded relay lost head/tail: %q", relayReqMsg)
		}
		if !strings.Contains(relayReqMsg, "Only the start and end are shown here.") || strings.Contains(relayReqMsg, "read_artifact") {
			t.Fatalf("zero-tool relay receipt should not point at read_artifact: %q", relayReqMsg)
		}

		// Subsequent normal turn has read_artifact and can open the stored relay artifact.
		core.WithConversation(ctx, "followup", func(turn *core.Turn) {
			if !Drain(Complete(turn, "read the full report"), func(string) {}) {
				t.Fatal("follow-up Complete failed")
			}
		}, nil)
		if !strings.Contains(readArtifactOut, "HEAD_MARKER") {
			t.Fatalf("later turn could not read relay artifact via read_artifact: %q", readArtifactOut)
		}
	})

	t.Run("BoundForStorage uses live main-turn floor and readable receipt", func(t *testing.T) {
		sys := mocktest.NewMockSystem(t)
		sys.ToolRegistry.Register(&tools.Func{
			Name: "heavy_tool",
			Desc: strings.Repeat("large schema description for testing floor share. ", 250),
			Run:  func(context.Context, tools.Args) (string, error) { return "ok", nil },
		})
		budget := MinContext(sys.GetConfig(), sys.GetToolRegistry())
		mocktest.SetConfig(t, sys, func(c *config.Configuration) { c.Session.MaxContext = budget })
		sys.Memory.SetBudget(budget)
		ctx := mocktest.NewMockContext().WithSystem(sys)

		big := "START " + strings.Repeat("channel memory line\n", 1500) + " END"
		var bounded messages.ChatMessage
		core.WithConversation(ctx, "store", func(turn *core.Turn) {
			bounded = BoundForStorage(turn, messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: big})
			// At MinContext, main-turn share is messageFloorTokens (256), whereas zero-tool floor would be much larger.
			if tokens := messages.EstimateMessageTokens(bounded); tokens > messageFloorTokens {
				t.Fatalf("BoundForStorage message is %d tokens, exceeds main-turn floor share %d", tokens, messageFloorTokens)
			}
			if !strings.Contains(bounded.Content, polly.BuiltinReadArtifact) {
				t.Fatalf("BoundForStorage receipt missing read_artifact hint: %q", bounded.Content)
			}
			if len(bounded.Parts) != 1 || bounded.Parts[0].Artifact == nil {
				t.Fatalf("BoundForStorage missing artifact ref: %+v", bounded.Parts)
			}
			r, err := turn.Conversation.Artifacts().Open(context.Background(), bounded.Parts[0].Artifact.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if raw, _ := io.ReadAll(r); string(raw) != big {
				t.Fatal("stored artifact bytes do not match original message")
			}
		}, nil)
	})
}

func TestRunSubagentBoundsTaskForRestrictedSubagents(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	parent := tools.NewToolRegistry([]tools.Tool{
		&tools.Func{Name: "lookup", Desc: "look up", Run: func(context.Context, tools.Args) (string, error) { return "ok", nil }},
	}, tools.WithUnsafeNoSandbox())
	defer parent.Close()

	budget := MinContext(sys.GetConfig(), parent)
	mocktest.SetConfig(t, sys, func(c *config.Configuration) {
		c.Model.Model = "openai/gpt-4o"
		c.Session.MaxContext = budget
	})

	hugeTask := "TASK_HEAD " + strings.Repeat("subagent input line\n", 3000) + " TASK_TAIL"
	for _, tc := range []struct {
		name          string
		tools         []string
		restrictTools bool
		wantReadable  bool
	}{
		{"zero-tool restricted subagent", nil, true, false},
		{"allowlisted subagent", []string{"lookup"}, true, false},
		{"unrestricted subagent", nil, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sentTask string
			model := &PollyLLM{client: completionFunc(func(_ context.Context, req *polly.CompletionRequest) messages.ChatMessage {
				sentTask = req.Messages[len(req.Messages)-1].Content
				return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "ok", StopReason: messages.StopReasonEndTurn}
			})}
			conv := sys.Conversation(t, "#sub-"+tc.name)
			if _, err := model.RunSubagent(context.Background(), core.SubagentSpec{
				Task:          hugeTask,
				Label:         "child",
				Tools:         tc.tools,
				RestrictTools: tc.restrictTools,
				Registry:      parent,
				Config:        sys.GetConfig(),
				Artifacts:     conv.Artifacts(),
			}); err != nil {
				t.Fatalf("RunSubagent failed: %v", err)
			}
			if !strings.Contains(sentTask, "TASK_HEAD") || !strings.Contains(sentTask, "TASK_TAIL") {
				t.Fatalf("bounded task lost head/tail: %q", sentTask)
			}
			if len(sentTask) >= len(hugeTask) {
				t.Fatalf("task was not bounded: sent %d bytes vs %d", len(sentTask), len(hugeTask))
			}
			hasReadHint := strings.Contains(sentTask, "Use read_artifact")
			if hasReadHint != tc.wantReadable {
				t.Fatalf("task receipt read_artifact hint = %v, want %v: %q", hasReadHint, tc.wantReadable, sentTask)
			}
		})
	}
}
