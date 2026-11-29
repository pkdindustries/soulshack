package subagents

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/subagent"
	"github.com/alexschlessinger/pollytool/tools"

	"pkdindustries/soulshack/internal/core"
	"pkdindustries/soulshack/internal/llm"
	"pkdindustries/soulshack/internal/memory"
)

const (
	defaultLabel = "subagent"
	// maxLabelRunes caps model-supplied subagent labels to keep IRC actions readable.
	maxLabelRunes = 40

	// maxVerbatimBytes and maxVerbatimChunks bound fallback verbatim replies to prevent IRC floods.
	maxVerbatimBytes        = 1500
	maxVerbatimChunks       = 8
	verbatimTruncatedSuffix = " ... (truncated)"
)

// defaultTimeout applies when the configured limit is <= 0; unlike elsewhere, zero is not unlimited.
const defaultTimeout = 15 * time.Minute

// Register adds the spawn and list tools to registry.
func Register(registry *tools.ToolRegistry, tracker *Tracker) {
	registry.Register(newSpawnTool(tracker))
	registry.MarkAlwaysAllowed(subagent.ToolName)

	registry.Register(newListTool(tracker))
	registry.MarkAlwaysAllowed(listToolName)
}

// sanitizeLabel strips control characters/newlines, collapses whitespace, and caps length.
func sanitizeLabel(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	inSpace := false
	runes := 0
	for _, r := range raw {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			if b.Len() > 0 && !inSpace {
				inSpace = true
			}
			continue
		}
		if inSpace {
			if runes+1 >= maxLabelRunes {
				break
			}
			b.WriteByte(' ')
			runes++
			inSpace = false
		}
		if runes >= maxLabelRunes {
			break
		}
		b.WriteRune(r)
		runes++
	}
	label := strings.TrimSpace(b.String())
	if label == "" {
		return defaultLabel
	}
	return label
}

func loggerFor(chat core.ChatContextInterface) *slog.Logger {
	if chat != nil {
		if l := chat.GetLogger(); l != nil {
			return l
		}
	}
	return core.GetLogger()
}

// newSpawnTool uses polly's tool name with soulshack's own schema; polly's
// subagent.Tool would still accept workspace, isolation and wait arguments.
func newSpawnTool(tracker *Tracker) tools.Tool {
	return &tools.Func{
		Name:        subagent.ToolName,
		LongRunning: true,
		Coordinator: true,
		Desc:        "Hand a self-contained task to a child agent that works in the background. Use it for work that would take long enough to leave the channel waiting: research, reading something large, anything with many tool calls. The child starts with no context beyond the brief you write, so state the goal, whatever facts it needs, and what to report back. It cannot talk to the channel or spawn agents of its own, and it reports only to you. This call returns as soon as the child has started; its reply arrives later as a message. Say in the channel that you have delegated, then carry on: do not claim the result before it arrives.",
		Params: schema.Params{
			"task":  schema.S("The complete brief for the agent. It starts with no other context."),
			"label": schema.S("Two to five words naming the job, shown in the channel while it runs."),
			"tools": schema.Strings("Names or globs of the tools the agent may use. Omitted: whatever it can inherit."),
		},
		Required: []string{"task", "label"},
		Run: func(ctx context.Context, args tools.Args) (string, error) {
			task := strings.TrimSpace(args.String("task"))
			if task == "" {
				return "", tools.NewToolError("task is required: the complete brief for the agent", "INVALID_ARGS")
			}
			result, err := spawn(ctx, tracker, subagent.Request{
				Task:  task,
				Label: args.String("label"),
				Tools: args.StringSlice("tools"),
			})
			if err != nil {
				return "", tools.NewToolError(err.Error(), "SPAWN_REFUSED")
			}
			return result.String(), nil
		},
	}
}

// spawn starts a child and returns without waiting for it.
func spawn(ctx context.Context, tracker *Tracker, req subagent.Request) (subagent.Result, error) {
	chat, err := chatFor(ctx)
	if err != nil {
		return subagent.Result{}, err
	}

	cfg := chat.GetConfig()
	label := sanitizeLabel(req.Label)
	sys := chat.GetSystem()
	registry := sys.GetToolRegistry()

	// Validate requested tools synchronously before admitting or announcing to IRC.
	if err := llm.ValidateSubagentTools(registry, req.Tools); err != nil {
		return subagent.Result{}, err
	}

	sessionCtx, cancelSession := context.WithCancel(context.Background())

	id, err := tracker.admit(core.AgentInfo{
		Label:        label,
		Conversation: chat.GetConversationKey(),
		Source:       chat.GetSource(),
		Started:      time.Now(),
	}, cfg.Bot.SubagentMax, cfg.Bot.SubagentMaxPerChat, cancelSession)
	if err != nil {
		cancelSession()
		return subagent.Result{}, err
	}

	spec := core.SubagentSpec{
		Task:     req.Task,
		Label:    label,
		Tools:    req.Tools,
		Registry: registry,
		Config:   cfg,
	}

	done := make(chan struct{})
	started := make(chan struct{})
	ok := sys.Go(func(runCtx context.Context) {
		defer close(done)
		defer tracker.forget(id)
		defer cancelSession()
		<-started
		run(runCtx, sessionCtx, chat, spec)
	})
	if !ok {
		tracker.forget(id)
		cancelSession()
		return subagent.Result{}, errors.New("bot is shutting down")
	}

	// Announced regardless of showtoolactions: the turn ends with work outstanding.
	chat.ReplyAction("delegating: " + label)
	loggerFor(chat).Info("agent_started", "agent", label, "model", cfg.Bot.SubagentModel)
	close(started)

	return subagent.Result{Started: true, Session: label, Done: done}, nil
}

// run works the child to completion and delivers its report.
func run(runCtx, sessionCtx context.Context, chat core.ChatContextInterface, spec core.SubagentSpec) {
	logger := loggerFor(chat).With("agent", spec.Label)
	defer func() {
		if r := recover(); r != nil {
			logger.Error("agent_panic", "panic", r, "stack", string(debug.Stack()))
			if runCtx.Err() == nil && sessionCtx.Err() == nil {
				chat.ReplyAction(fmt.Sprintf("%s failed: internal error", spec.Label))
			}
		}
	}()

	// lifecycleCtx cancels on either bot shutdown (runCtx) or explicit session cancel (/clear).
	lifecycleCtx, cancelLifecycle := context.WithCancel(runCtx)
	defer cancelLifecycle()
	stopSessionWatch := context.AfterFunc(sessionCtx, cancelLifecycle)
	defer stopSessionWatch()

	// Derived from the bot's context with admin privileges stripped.
	timeout := spec.Config.Bot.SubagentTimeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	execChat, cancelExec := chat.UnprivilegedBackground(timeout)
	stopExecWatch := context.AfterFunc(lifecycleCtx, cancelExec)

	started := time.Now()

	// Scratch conversation for artifacts, so large tool output stays out of requests.
	var result core.SubagentResult
	var err error
	if scratchErr := execChat.GetSystem().GetMemory().WithScratch(execChat, func(scratch *memory.Conversation) {
		spec.Artifacts = scratch.Artifacts()
		result, err = execChat.GetSystem().GetLLM().RunSubagent(execChat, spec)
	}); scratchErr != nil {
		err = scratchErr
	}
	execErr := execChat.Err()
	stopExecWatch()
	cancelExec()
	duration := time.Since(started)

	if err != nil {
		switch {
		// Bot shutdown or explicit /clear cancellation: stay silent.
		case lifecycleCtx.Err() != nil || errors.Is(execErr, context.Canceled):
			logger.Info("agent_canceled", "duration_ms", duration.Milliseconds())
		// Timeout: the channel was promised a report, so say it gave up.
		case errors.Is(execErr, context.DeadlineExceeded):
			logger.Error("agent_timeout", "duration_ms", duration.Milliseconds())
			execChat.ReplyAction(fmt.Sprintf("%s gave up after %s", spec.Label, duration.Round(time.Second)))
		default:
			logger.Error("agent_failed", "duration_ms", duration.Milliseconds(), "error", err)
			execChat.ReplyAction(fmt.Sprintf("%s failed: %s", spec.Label, llm.SanitizeError(err)))
		}
		return
	}

	logger.Info("agent_complete",
		"duration_ms", duration.Milliseconds(),
		"input_tokens", result.InputTokens,
		"output_tokens", result.OutputTokens,
	)
	deliverWithLifecycle(lifecycleCtx, execChat, spec, result.Text)
}

// deliver queues the report as a turn of its own for the bot to answer.
func deliver(chat core.ChatContextInterface, spec core.SubagentSpec, text string) {
	deliverWithLifecycle(context.Background(), chat, spec, text)
}

func deliverWithLifecycle(lifecycleCtx context.Context, chat core.ChatContextInterface, spec core.SubagentSpec, text string) {
	label := sanitizeLabel(spec.Label)
	text = strings.TrimSpace(text)
	if text == "" {
		text = "(the agent returned no reply)"
	}

	// Own budget, not the child's leftovers: one timeout to wait for the conversation, one to answer.
	budget := 2 * spec.Config.API.Timeout
	if budget <= 0 {
		budget = defaultTimeout
	}
	deliveryChat, cancel := chat.UnprivilegedBackground(budget)
	defer cancel()
	stopWatch := context.AfterFunc(lifecycleCtx, cancel)
	defer stopWatch()

	// Distinguish shutdown / explicit session cancellation from provider/LLM or timeout failures.
	isShutdownOrCanceled := func() bool {
		return lifecycleCtx.Err() != nil || errors.Is(deliveryChat.Err(), context.Canceled)
	}

	if isShutdownOrCanceled() {
		loggerFor(deliveryChat).Info("agent_delivery_canceled", "agent", label)
		return
	}

	core.WithConversation(deliveryChat, "subagent", func(turn *core.Turn) {
		if isShutdownOrCanceled() {
			loggerFor(deliveryChat).Info("agent_delivery_canceled", "agent", label)
			return
		}
		// Conversation forgotten: relay verbatim rather than answer out of context.
		if turn.Conversation.Len() == 0 {
			replyVerbatim(turn, turn.Reply, label, text)
			return
		}
		answered := llm.Drain(llm.CompleteWithoutDelegating(turn, fmt.Sprintf("(agent:%s) %s", label, text)), turn.Reply)
		// A failed or silent relay still owes the channel the report unless canceled by shutdown or /clear.
		if !answered {
			if isShutdownOrCanceled() {
				loggerFor(deliveryChat).Info("agent_delivery_canceled", "agent", label)
				return
			}
			loggerFor(deliveryChat).Warn("agent_relay_incomplete", "agent", label)
			replyVerbatim(turn, turn.Reply, label, text)
		}
	}, func(err error) {
		if isShutdownOrCanceled() {
			loggerFor(deliveryChat).Info("agent_delivery_canceled", "agent", label)
			return
		}
		// Conversation stayed busy, full, or unavailable past the budget.
		loggerFor(deliveryChat).Warn("agent_delivery_queued_out", "agent", label, "error", err)
		replyVerbatim(deliveryChat, deliveryChat.Reply, label, text)
	})
}

func replyVerbatim(chat core.ChatContextInterface, reply func(string), label, text string) {
	chunks := make(chan string, 10)
	framer := chat.NewChunkWriter(chunks)
	bounded := boundVerbatim(verbatim(label, text), maxVerbatimBytes)
	go func() {
		framer.Write(bounded)
		framer.Flush()
		close(chunks)
	}()

	var out []string
	truncatedChunks := false
	for chunk := range chunks {
		if len(out) < maxVerbatimChunks {
			out = append(out, chunk)
		} else {
			truncatedChunks = true
		}
	}
	if truncatedChunks {
		loggerFor(chat).Warn("agent_verbatim_truncated", "agent", label, "max_chunks", maxVerbatimChunks)
		// Indicate truncation in the final delivered chunk without exceeding its length.
		if n := len(out); n > 0 && !strings.HasSuffix(out[n-1], verbatimTruncatedSuffix) && !strings.HasSuffix(out[n-1], "...") {
			out[n-1] = appendEllipsisWithin(out[n-1], len(out[n-1]))
		}
	}
	for _, chunk := range out {
		reply(chunk)
	}
}

func boundVerbatim(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	keep := maxBytes - len(verbatimTruncatedSuffix)
	if keep <= 0 {
		return verbatimTruncatedSuffix
	}
	for keep > 0 && !utf8.RuneStart(s[keep]) {
		keep--
	}
	return strings.TrimRightFunc(s[:keep], unicode.IsSpace) + verbatimTruncatedSuffix
}

func appendEllipsisWithin(s string, limit int) string {
	const ellipsis = "..."
	if limit < len(ellipsis) {
		return s
	}
	keep := min(len(s), limit-len(ellipsis))
	for keep > 0 && !utf8.RuneStart(s[keep]) {
		keep--
	}
	return strings.TrimRightFunc(s[:keep], unicode.IsSpace) + ellipsis
}

func verbatim(label, text string) string {
	return fmt.Sprintf("[%s] %s", label, text)
}
