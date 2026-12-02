package subagents

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/subagent"
	"github.com/alexschlessinger/pollytool/tools"

	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/core"
	"pkdindustries/soulshack/internal/llm"
	"pkdindustries/soulshack/internal/memory"
)

const (
	defaultLabel = "subagent"
	// maxLabelRunes caps model-supplied subagent labels to keep IRC actions readable.
	maxLabelRunes = 40

	// maxVerbatimBytes and maxVerbatimChunks bound fallback/direct replies to prevent IRC floods.
	maxVerbatimBytes        = 1500
	maxVerbatimChunks       = 8
	verbatimTruncatedSuffix = " ... (truncated)"
)

// defaultTimeout applies when the configured limit is <= 0; unlike elsewhere, zero is not unlimited.
const defaultTimeout = 15 * time.Minute

// LaunchResult reports a launched background child agent.
type LaunchResult = subagent.Result

// LaunchRequest configures a background child agent run initiated either by
// spawn_agent or by an IRC event trigger (AgentBehavior).
type LaunchRequest struct {
	Task            string
	Label           string
	Model           string
	Prompt          string
	ThinkingEffort  string
	MaxTokens       int
	Temperature     *float32
	TopP            *float64
	TopK            *int
	MinP            *float64
	PresencePenalty *float64
	Tools           []string
	RestrictTools  bool
	// Registry optionally overrides the parent tool registry for YAML agents that
	// loaded path-specified tools not exposed to the main bot.
	Registry       *tools.ToolRegistry
	Timeout        time.Duration
	Memory         string // "" or "scratch" (default) | "channel"
	Reply          string // "" or "relay" (default) | "direct" | "silent"
	Announce       bool   // emit "delegating: <label>" action on launch
	OnFinish       func() // guaranteed to run once when background work finishes (or on sync error if OnReject is nil)
	OnReject       func() // optional alternative to OnFinish called when Launch fails synchronously before starting
	// Triggered marks a run started by a YAML agent's IRC trigger. Such runs are bounded by
	// the agent's own max_concurrent and rate_limit, so they neither count against nor are
	// refused by spawn_agent's --subagentmax / --subagentmaxperchat caps.
	Triggered bool
	// Passive marks a run nobody asked for (a trigger that matched ordinary chatter). Its
	// failures, timeouts and empty reports are logged, never posted: the channel was not
	// promised a report, and an outage must not turn every matching line into an error line.
	Passive bool
}

type deliveryOptions struct {
	// passive suppresses failure, timeout and empty-report lines; see LaunchRequest.Passive.
	passive    bool
	memoryMode string
	replyMode  string
	announce   bool
}

// Register adds the spawn and list tools to registry. Any configured presets that
// allow delegation are listed in spawn_agent's description.
func Register(registry *tools.ToolRegistry, tracker *Tracker, presets ...config.AgentConfig) {
	registry.Register(newSpawnTool(tracker, presets...))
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

func spawnToolDescription(presets []config.AgentConfig) string {
	base := "Hand a self-contained task to a child agent that works in the background. Use it for work that would take long enough to leave the channel waiting: research, reading something large, anything with many tool calls. You can either delegate to a named YAML preset via the agent parameter or configure an ad-hoc child directly (model, prompt, tools, timeout, reply, memory, effort). The child starts with no context beyond the brief you write unless memory is \"channel\". It cannot talk to the channel directly with IRC tools or spawn agents of its own. This call returns as soon as the child has started; its reply arrives later. Say in the channel that you have delegated, then carry on: do not claim the result before it arrives."

	var lines []string
	for _, preset := range presets {
		if !preset.AllowsDelegation() || strings.TrimSpace(preset.Name) == "" {
			continue
		}
		desc := strings.TrimSpace(preset.Description)
		if desc != "" {
			lines = append(lines, fmt.Sprintf("- %s: %s", preset.Name, desc))
		} else {
			lines = append(lines, fmt.Sprintf("- %s", preset.Name))
		}
	}
	if len(lines) == 0 {
		return base
	}
	return base + "\n\nAvailable agent presets (pass via the \"agent\" parameter):\n" + strings.Join(lines, "\n")
}

// newSpawnTool uses polly's tool name with soulshack's own schema; polly's
// subagent.Tool would still accept workspace, isolation and wait arguments.
func newSpawnTool(tracker *Tracker, presets ...config.AgentConfig) tools.Tool {
	return &tools.Func{
		Name:        subagent.ToolName,
		LongRunning: true,
		Coordinator: true,
		ParentOnly:  true,
		Desc:        spawnToolDescription(presets),
		Params: schema.Params{
			"task":            schema.S("The complete brief for the agent. It starts with no other context unless memory is \"channel\"."),
			"label":           schema.S("Two to five words naming the job, shown in the channel while it runs. Defaults to the preset name when agent is set."),
			"agent":           schema.S("Optional name of a configured YAML agent preset to delegate to."),
			"tools":           schema.Strings("Names or globs of tools the agent may use. With agent, can only narrow the preset's allowlist; without agent, omitted inherits child-safe tools."),
			"model":           schema.S("Optional model override (provider/model)."),
			"prompt":          schema.S("Optional custom system prompt for the child agent."),
			"timeout":         schema.S("Optional execution timeout duration (e.g. \"30s\", \"2m\"), clamped to the operator limit."),
			"reply":           schema.Enum("How to deliver the child's reply: relay through the main bot (default), direct to the channel, or silent.", "relay", "direct", "silent"),
			"memory":          schema.Enum("Memory mode: scratch (isolated, default) or channel (reads channel history snapshot and records direct/silent results).", "scratch", "channel"),
			"effort":  schema.S("Optional reasoning effort override (off, dynamic, minimal, low, medium, high, xhigh, max, or token budget)."),
		},
		Required: []string{"task"},
		Run: func(ctx context.Context, args tools.Args) (string, error) {
			task := strings.TrimSpace(args.String("task"))
			if task == "" {
				return "", tools.NewToolError("task is required: the complete brief for the agent", "INVALID_ARGS")
			}

			chat, err := chatFor(ctx)
			if err != nil {
				return "", tools.NewToolError(err.Error(), "SPAWN_REFUSED")
			}

			req, err := buildSpawnLaunchRequest(chat, task, args)
			if err != nil {
				return "", tools.NewToolError(err.Error(), "SPAWN_REFUSED")
			}

			// A named agent's max_concurrent and rate_limit bind however it is started,
			// so this takes the same limiter its IRC triggers do.
			if name := strings.TrimSpace(args.String("agent")); name != "" {
				if preset, ok := chat.GetConfig().AgentByName(name); ok {
					limiter := tracker.LimiterFor(*preset)
					if acquired, reason := limiter.TryAcquire(time.Now()); !acquired {
						return "", tools.NewToolError(
							fmt.Sprintf("agent %q is busy (%s); try again later", preset.Name, reason), "SPAWN_REFUSED")
					}
					req.OnFinish = limiter.Release
					req.OnReject = limiter.ReleaseUnused
				}
			}

			result, err := Launch(chat, tracker, req)
			if err != nil {
				return "", tools.NewToolError(err.Error(), "SPAWN_REFUSED")
			}
			return result.String(), nil
		},
	}
}

func buildSpawnLaunchRequest(chat core.ChatContextInterface, task string, args tools.Args) (LaunchRequest, error) {
	cfg := chat.GetConfig()
	if cfg == nil {
		return LaunchRequest{}, errors.New("bot configuration is unavailable")
	}
	sys := chat.GetSystem()
	if sys == nil {
		return LaunchRequest{}, errors.New("bot system is unavailable")
	}

	req := LaunchRequest{
		Task:     task,
		Announce: true,
	}

	reqTools, toolsProvided, err := parseToolsArg(args)
	if err != nil {
		return LaunchRequest{}, err
	}

	agentName := strings.TrimSpace(args.String("agent"))
	var preset *config.AgentConfig
	if agentName != "" {
		found, ok := cfg.AgentByName(agentName)
		if !ok {
			return LaunchRequest{}, fmt.Errorf("unknown agent %q", agentName)
		}
		if !found.AllowsDelegation() {
			return LaunchRequest{}, fmt.Errorf("agent %q does not allow delegation", found.Name)
		}
		preset = found
		req.Label = preset.Name
		req.Model = preset.Model
		req.Prompt = preset.Prompt
		req.ThinkingEffort = preset.ThinkingEffort
		req.MaxTokens = preset.MaxTokens
		if preset.Temperature != nil {
			v := *preset.Temperature
			req.Temperature = &v
		}
		if preset.TopP != nil {
			v := *preset.TopP
			req.TopP = &v
		}
		if preset.TopK != nil {
			v := *preset.TopK
			req.TopK = &v
		}
		if preset.MinP != nil {
			v := *preset.MinP
			req.MinP = &v
		}
		if preset.PresencePenalty != nil {
			v := *preset.PresencePenalty
			req.PresencePenalty = &v
		}
		req.Tools = slices.Clone(preset.Tools)
		req.RestrictTools = true
		req.Registry = sys.GetAgentToolRegistry(preset.Name)
		req.Timeout = preset.Timeout
		req.Memory = preset.EffectiveMemory()
		req.Reply = preset.EffectiveReply()
	}

	if label := strings.TrimSpace(args.String("label")); label != "" {
		req.Label = label
	}
	if model := strings.TrimSpace(args.String("model")); model != "" {
		if hasSpaceOrControl(model) {
			return LaunchRequest{}, fmt.Errorf("invalid model %q: cannot contain whitespace or control characters", model)
		}
		req.Model = model
	}
	if prompt := args.String("prompt"); strings.TrimSpace(prompt) != "" {
		req.Prompt = prompt
	}
	effort := strings.TrimSpace(args.String("effort"))
	if effort == "" {
		effort = strings.TrimSpace(args.String("thinking_effort"))
	}
	if effort != "" {
		if err := config.ValidateThinkingEffort(effort); err != nil {
			return LaunchRequest{}, fmt.Errorf("invalid effort: %w", err)
		}
		req.ThinkingEffort = effort
	}
	if reply := strings.TrimSpace(args.String("reply")); reply != "" {
		if err := config.ValidateAgentReply(reply); err != nil {
			return LaunchRequest{}, fmt.Errorf("invalid reply: %w", err)
		}
		req.Reply = reply
	}
	if mem := strings.TrimSpace(args.String("memory")); mem != "" {
		if err := config.ValidateAgentMemory(mem); err != nil {
			return LaunchRequest{}, fmt.Errorf("invalid memory: %w", err)
		}
		req.Memory = mem
	}
	if rawTimeout := strings.TrimSpace(args.String("timeout")); rawTimeout != "" {
		d, err := time.ParseDuration(rawTimeout)
		if err != nil {
			return LaunchRequest{}, fmt.Errorf("invalid timeout %q: %w", rawTimeout, err)
		}
		if d <= 0 {
			return LaunchRequest{}, fmt.Errorf("invalid timeout %q: must be positive", rawTimeout)
		}
		if capDur := operatorTimeoutCap(cfg); capDur > 0 && d > capDur {
			d = capDur
		}
		req.Timeout = d
	}

	if toolsProvided {
		if preset != nil {
			narrowed, err := narrowPresetTools(req.Registry, *preset, reqTools)
			if err != nil {
				return LaunchRequest{}, err
			}
			req.Tools = narrowed
			req.RestrictTools = true
		} else {
			req.Tools = reqTools
			req.RestrictTools = true
		}
	}

	return req, nil
}

func operatorTimeoutCap(cfg *config.Configuration) time.Duration {
	if cfg != nil && cfg.Bot != nil && cfg.Bot.SubagentTimeout > 0 {
		return cfg.Bot.SubagentTimeout
	}
	if cfg != nil && cfg.API != nil && cfg.API.Timeout > 0 {
		return cfg.API.Timeout
	}
	return defaultTimeout
}

func parseToolsArg(args tools.Args) ([]string, bool, error) {
	raw, exists := args["tools"]
	if !exists || raw == nil {
		return nil, false, nil
	}
	switch v := raw.(type) {
	case []string:
		seen := make(map[string]bool, len(v))
		out := make([]string, 0, len(v))
		for _, item := range v {
			if err := config.ValidateToolPattern(item); err != nil {
				return nil, true, err
			}
			if !seen[item] {
				seen[item] = true
				out = append(out, item)
			}
		}
		return out, true, nil
	case []any:
		seen := make(map[string]bool, len(v))
		out := make([]string, 0, len(v))
		for _, elem := range v {
			s, ok := elem.(string)
			if !ok {
				return nil, true, errors.New("tools entries must be strings")
			}
			if err := config.ValidateToolPattern(s); err != nil {
				return nil, true, err
			}
			if !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
		return out, true, nil
	default:
		return nil, true, errors.New("tools must be an array of strings")
	}
}

// narrowPresetTools enforces that caller-supplied tool patterns alongside a named
// YAML preset can only narrow (never widen) the preset's allowlist.
func narrowPresetTools(registry *tools.ToolRegistry, preset config.AgentConfig, requested []string) ([]string, error) {
	if len(requested) == 0 {
		return nil, nil
	}
	if len(preset.Tools) == 0 {
		return nil, fmt.Errorf("agent %q allows no tools; cannot grant %v", preset.Name, requested)
	}

	for _, pattern := range requested {
		if err := config.ValidateToolPattern(pattern); err != nil {
			return nil, err
		}
		if !patternSubsumedByAny(pattern, preset.Tools) {
			return nil, fmt.Errorf("tool pattern %q exceeds agent %q allowlist", pattern, preset.Name)
		}
	}

	if registry != nil {
		for _, tool := range registry.All() {
			if tool == nil {
				continue
			}
			name := tool.GetName()
			if name == subagent.ToolName || name == listToolName || core.IsChannelWriteTool(tool) {
				continue
			}
			if matchesAnyPattern(requested, name) && !matchesAnyPattern(preset.Tools, name) {
				return nil, fmt.Errorf("requested tools grant %q which is not permitted by agent %q", name, preset.Name)
			}
		}
	}

	return requested, nil
}

func matchesAnyPattern(patterns []string, name string) bool {
	for _, p := range patterns {
		if p == "" {
			continue
		}
		if matched, err := path.Match(p, name); err == nil && matched {
			return true
		}
	}
	return false
}

// patternSubsumedByAny reports whether every string matched by reqPattern is
// guaranteed to also match at least one pattern in allowPatterns under path.Match.
func patternSubsumedByAny(reqPattern string, allowPatterns []string) bool {
	for _, allow := range allowPatterns {
		if patternSubsumedBy(reqPattern, allow) {
			return true
		}
	}
	return false
}

func patternSubsumedBy(reqPattern, allowPattern string) bool {
	if reqPattern == allowPattern {
		return true
	}
	// path.Match's '*' never matches '/', but a character class in the request can
	// ("[^x]" does), so a request holding either is not provably narrower.
	if allowPattern == "*" {
		return !strings.ContainsAny(reqPattern, "/[")
	}
	// Literal requested tool name: check directly against allowPattern.
	if !strings.ContainsAny(reqPattern, "*?[\\") {
		matched, err := path.Match(allowPattern, reqPattern)
		return err == nil && matched
	}
	// Single-wildcard allowPattern (<prefix>*<suffix>, no ?, [, ], or \):
	// subsumes any reqPattern with the same prefix & suffix and no '/' in the wildcard span.
	if !strings.ContainsAny(allowPattern, "?[]\\") && strings.Count(allowPattern, "*") == 1 {
		prefix, suffix, _ := strings.Cut(allowPattern, "*")
		if len(reqPattern) >= len(prefix)+len(suffix) &&
			strings.HasPrefix(reqPattern, prefix) &&
			strings.HasSuffix(reqPattern, suffix) {
			mid := reqPattern[len(prefix) : len(reqPattern)-len(suffix)]
			return !strings.ContainsAny(mid, "/[")
		}
	}
	return false
}

func hasSpaceOrControl(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) >= 0
}

// spawn starts an ad-hoc child from a polly subagent.Request without waiting for it.
func spawn(ctx context.Context, tracker *Tracker, req subagent.Request) (subagent.Result, error) {
	chat, err := chatFor(ctx)
	if err != nil {
		return subagent.Result{}, err
	}
	return Launch(chat, tracker, LaunchRequest{
		Task:          req.Task,
		Label:         req.Label,
		Tools:         req.Tools,
		RestrictTools: len(req.Tools) > 0,
		Announce:      true,
	})
}

// Launch starts a background child agent tracked by tracker and System.Go.
// OnFinish (if non-nil) is guaranteed to run exactly once when background work
// finishes; if Launch fails synchronously before starting, OnReject runs instead
// when set, otherwise OnFinish runs.
func Launch(chat core.ChatContextInterface, tracker *Tracker, req LaunchRequest) (LaunchResult, error) {
	var finishOnce sync.Once
	finish := func() {
		if req.OnFinish != nil {
			finishOnce.Do(req.OnFinish)
		}
	}
	reject := func() {
		if req.OnReject != nil {
			finishOnce.Do(req.OnReject)
			return
		}
		finish()
	}

	launched := false
	admitted := false
	var id uint64
	var cancelSession context.CancelFunc
	defer func() {
		if !launched {
			if admitted && tracker != nil {
				tracker.forget(id)
			}
			if cancelSession != nil {
				cancelSession()
			}
			reject()
		}
	}()

	if chat == nil {
		reject()
		return LaunchResult{}, errors.New("chat context is nil")
	}
	sys := chat.GetSystem()
	if sys == nil {
		reject()
		return LaunchResult{}, errors.New("bot system is unavailable")
	}
	cfg := chat.GetConfig()
	if cfg == nil {
		reject()
		return LaunchResult{}, errors.New("bot configuration is unavailable")
	}

	task := strings.TrimSpace(req.Task)
	if task == "" {
		reject()
		return LaunchResult{}, errors.New("task is required")
	}

	memoryMode := strings.TrimSpace(req.Memory)
	if memoryMode == "" {
		memoryMode = "scratch"
	}
	if err := config.ValidateAgentMemory(memoryMode); err != nil {
		reject()
		return LaunchResult{}, fmt.Errorf("invalid memory: %w", err)
	}

	replyMode := strings.TrimSpace(req.Reply)
	if replyMode == "" {
		replyMode = "relay"
	}
	if err := config.ValidateAgentReply(replyMode); err != nil {
		reject()
		return LaunchResult{}, fmt.Errorf("invalid reply: %w", err)
	}

	model := strings.TrimSpace(req.Model)
	if model != "" && hasSpaceOrControl(model) {
		reject()
		return LaunchResult{}, fmt.Errorf("invalid model %q: cannot contain whitespace or control characters", model)
	}

	thinkingEffort := strings.TrimSpace(req.ThinkingEffort)
	if thinkingEffort != "" {
		if err := config.ValidateThinkingEffort(thinkingEffort); err != nil {
			reject()
			return LaunchResult{}, fmt.Errorf("invalid thinking_effort: %w", err)
		}
	}

	if err := config.ValidateMaxTokens(req.MaxTokens); err != nil {
		reject()
		return LaunchResult{}, fmt.Errorf("invalid max_tokens: %w", err)
	}

	var temp *float32
	if req.Temperature != nil {
		if err := config.ValidateTemperature(float64(*req.Temperature)); err != nil {
			reject()
			return LaunchResult{}, fmt.Errorf("invalid temperature: %w", err)
		}
		v := *req.Temperature
		temp = &v
	}

	var topP *float64
	if req.TopP != nil {
		if err := config.ValidateTopP(*req.TopP); err != nil {
			reject()
			return LaunchResult{}, fmt.Errorf("invalid top_p: %w", err)
		}
		v := *req.TopP
		topP = &v
	}

	var topK *int
	if req.TopK != nil {
		if err := config.ValidateTopK(*req.TopK); err != nil {
			reject()
			return LaunchResult{}, fmt.Errorf("invalid top_k: %w", err)
		}
		v := *req.TopK
		topK = &v
	}

	var minP *float64
	if req.MinP != nil {
		if err := config.ValidateMinP(*req.MinP); err != nil {
			reject()
			return LaunchResult{}, fmt.Errorf("invalid min_p: %w", err)
		}
		v := *req.MinP
		minP = &v
	}

	var presencePenalty *float64
	if req.PresencePenalty != nil {
		if err := config.ValidatePresencePenalty(*req.PresencePenalty); err != nil {
			reject()
			return LaunchResult{}, fmt.Errorf("invalid presence_penalty: %w", err)
		}
		v := *req.PresencePenalty
		presencePenalty = &v
	}

	if req.Timeout < 0 {
		reject()
		return LaunchResult{}, fmt.Errorf("invalid timeout: must be non-negative, got %s", req.Timeout)
	}

	label := sanitizeLabel(req.Label)
	registry := req.Registry
	if registry == nil {
		registry = sys.GetToolRegistry()
	}
	reqTools := slices.Clone(req.Tools)

	// Validate requested tools synchronously before admitting or announcing to IRC.
	if err := llm.ValidateSubagentToolsRestricted(registry, reqTools, req.RestrictTools); err != nil {
		reject()
		return LaunchResult{}, err
	}

	var sessionCtx context.Context
	sessionCtx, cancelSession = context.WithCancel(context.Background())

	var maxAgents, maxPerChat int
	if cfg != nil && cfg.Bot != nil {
		maxAgents = cfg.Bot.SubagentMax
		maxPerChat = cfg.Bot.SubagentMaxPerChat
	}
	if tracker != nil {
		var err error
		id, err = tracker.admit(core.AgentInfo{
			Label:        label,
			Conversation: chat.GetConversationKey(),
			Source:       chat.GetSource(),
			Started:      time.Now(),
		}, !req.Triggered, maxAgents, maxPerChat, cancelSession)
		if err != nil {
			cancelSession()
			reject()
			return LaunchResult{}, err
		}
		admitted = true
	}

	// Snapshot channel history read-only BEFORE launching RunSubagent so the
	// conversation lock is never held during child execution.
	var history []messages.ChatMessage
	if memoryMode == "channel" && sys.GetMemory() != nil {
		snap, err := core.InspectConversation(chat)
		if err != nil {
			loggerFor(chat).Warn("agent_history_snapshot_failed", "agent", label, "error", err)
		} else if snap.Exists && len(snap.Messages) > 0 {
			history = slices.Clone(snap.Messages)
		}
	}

	spec := core.SubagentSpec{
		Task:            task,
		Label:           label,
		Model:           model,
		Prompt:          req.Prompt,
		ThinkingEffort:  thinkingEffort,
		MaxTokens:       req.MaxTokens,
		Temperature:     temp,
		TopP:            topP,
		TopK:            topK,
		MinP:            minP,
		PresencePenalty: presencePenalty,
		Tools:           reqTools,
		RestrictTools:   req.RestrictTools,
		Timeout:         req.Timeout,
		History:         history,
		Registry:        registry,
		Config:          cfg,
	}

	opts := deliveryOptions{
		passive:    req.Passive,
		memoryMode: memoryMode,
		replyMode:  replyMode,
		announce:   req.Announce,
	}

	done := make(chan struct{})
	started := make(chan struct{})
	ok := sys.Go(func(runCtx context.Context) {
		defer close(done)
		defer finish()
		if tracker != nil {
			defer tracker.forget(id)
		}
		defer cancelSession()
		<-started
		run(runCtx, sessionCtx, chat, spec, opts)
	})
	if !ok {
		if tracker != nil {
			tracker.forget(id)
			admitted = false
		}
		cancelSession()
		reject()
		return LaunchResult{}, errors.New("bot is shutting down")
	}
	launched = true
	startedClosed := false
	defer func() {
		if !startedClosed {
			cancelSession()
			close(started)
		}
	}()

	if req.Announce {
		// Announced regardless of showtoolactions: the turn ends with work outstanding.
		chat.ReplyAction("delegating: " + label)
	}
	logModel := spec.Model
	if logModel == "" && cfg.Bot != nil {
		logModel = cfg.Bot.SubagentModel
	}
	loggerFor(chat).Info("agent_started", "agent", label, "model", logModel, "memory", memoryMode, "reply", replyMode)
	startedClosed = true
	close(started)

	return LaunchResult{Started: true, Session: label, Done: done}, nil
}

// run works the child to completion and delivers its report.
func run(runCtx, sessionCtx context.Context, chat core.ChatContextInterface, spec core.SubagentSpec, opts deliveryOptions) {
	logger := loggerFor(chat).With("agent", spec.Label)
	defer func() {
		if r := recover(); r != nil {
			logger.Error("agent_panic", "panic", r, "stack", string(debug.Stack()))
			if opts.replyMode != "silent" && !opts.passive && runCtx.Err() == nil && sessionCtx.Err() == nil {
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
	timeout := spec.Timeout
	if timeout <= 0 && spec.Config != nil && spec.Config.Bot != nil {
		timeout = spec.Config.Bot.SubagentTimeout
	}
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
		// Timeout: a requested run owes the channel a report, so say it gave up
		// (unless silent, or passive, where nobody was promised anything).
		case errors.Is(execErr, context.DeadlineExceeded):
			logger.Error("agent_timeout", "duration_ms", duration.Milliseconds())
			if opts.replyMode != "silent" && !opts.passive {
				execChat.ReplyAction(fmt.Sprintf("%s gave up after %s", spec.Label, duration.Round(time.Second)))
			}
		default:
			logger.Error("agent_failed", "duration_ms", duration.Milliseconds(), "error", err)
			if opts.replyMode != "silent" && !opts.passive {
				execChat.ReplyAction(fmt.Sprintf("%s failed: %s", spec.Label, llm.SanitizeError(err)))
			}
		}
		return
	}

	logger.Info("agent_complete",
		"duration_ms", duration.Milliseconds(),
		"input_tokens", result.InputTokens,
		"output_tokens", result.OutputTokens,
	)
	deliverWithLifecycle(lifecycleCtx, execChat, spec, result.Text, opts)
}

// deliver queues the report as a turn of its own for the bot to answer.
func deliver(chat core.ChatContextInterface, spec core.SubagentSpec, text string) {
	deliverWithLifecycle(context.Background(), chat, spec, text, deliveryOptions{
		memoryMode: "scratch",
		replyMode:  "relay",
		announce:   true,
	})
}

func deliverWithLifecycle(lifecycleCtx context.Context, chat core.ChatContextInterface, spec core.SubagentSpec, text string, opts deliveryOptions) {
	label := sanitizeLabel(spec.Label)
	text = strings.TrimSpace(text)

	replyMode := opts.replyMode
	if replyMode == "" {
		replyMode = "relay"
	}
	memoryMode := opts.memoryMode
	if memoryMode == "" {
		memoryMode = "scratch"
	}

	// Own budget, not the child's leftovers: one timeout to wait for the conversation, one to answer.
	// Taken from the live config: the child may have run for minutes since the launch snapshot.
	budgetCfg := spec.Config
	if sys := chat.GetSystem(); sys != nil {
		if live := sys.GetConfig(); live != nil && live.API != nil {
			budgetCfg = live
		}
	}
	var budget time.Duration
	if budgetCfg != nil && budgetCfg.API != nil {
		budget = 2 * budgetCfg.API.Timeout
	}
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

	switch replyMode {
	case "silent":
		if memoryMode == "channel" && text != "" {
			recordChannelMemory(deliveryChat, isShutdownOrCanceled, label, spec.Task, text)
		}
		return

	case "direct":
		if text == "" {
			if !opts.announce {
				return
			}
			text = "(the agent returned no reply)"
		}
		if isShutdownOrCanceled() {
			loggerFor(deliveryChat).Info("agent_delivery_canceled", "agent", label)
			return
		}
		replyDirect(deliveryChat, deliveryChat.Reply, label, text)
		if memoryMode == "channel" {
			recordChannelMemory(deliveryChat, isShutdownOrCanceled, label, spec.Task, text)
		}
		return

	default: // "relay"
		if text == "" {
			if opts.passive {
				return
			}
			text = "(the agent returned no reply)"
		}
		// Nothing to answer in context: relay verbatim without opening (and so creating)
		// a conversation that does not exist yet. Only short-circuit when !snap.Exists;
		// an existing-but-empty conversation may have an active turn or /clear in flight
		// and must serialize through WithConversation.
		if sys := deliveryChat.GetSystem(); sys != nil && sys.GetMemory() != nil {
			if snap, err := core.InspectConversation(deliveryChat); err == nil && !snap.Exists {
				if isShutdownOrCanceled() {
					loggerFor(deliveryChat).Info("agent_delivery_canceled", "agent", label)
					return
				}
				replyVerbatim(deliveryChat, deliveryChat.Reply, label, text)
				return
			}
		}
		core.WithConversation(deliveryChat, "subagent", func(turn *core.Turn) {
			if isShutdownOrCanceled() {
				loggerFor(deliveryChat).Info("agent_delivery_canceled", "agent", label)
				return
			}
			// Conversation forgotten: relay verbatim rather than answer out of context.
			if turn.Conversation.Len() == 0 {
				if isShutdownOrCanceled() {
					loggerFor(deliveryChat).Info("agent_delivery_canceled", "agent", label)
					return
				}
				replyVerbatim(turn, turn.Reply, label, text)
				return
			}
			answered := llm.Drain(llm.CompleteWithoutTools(turn, fmt.Sprintf("(agent:%s) %s", label, text)), turn.Reply)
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
}

func recordChannelMemory(deliveryChat core.ChatContextInterface, isShutdownOrCanceled func() bool, label, task, text string) {
	sys := deliveryChat.GetSystem()
	if sys == nil || sys.GetMemory() == nil {
		return
	}
	_ = core.WithConversation(deliveryChat, "agent-memory", func(turn *core.Turn) {
		if isShutdownOrCanceled() {
			loggerFor(deliveryChat).Info("agent_memory_record_canceled", "agent", label)
			return
		}
		msgs := make([]messages.ChatMessage, 0, 2)
		if task = strings.TrimSpace(task); task != "" {
			msgs = append(msgs, llm.BoundForStorage(turn, messages.ChatMessage{Role: messages.MessageRoleUser, Content: task}))
		}
		if text = strings.TrimSpace(text); text != "" {
			msgs = append(msgs, llm.BoundForStorage(turn, messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: text}))
		}
		if len(msgs) > 0 {
			if err := turn.Conversation.Append(msgs); err != nil {
				loggerFor(deliveryChat).Error("agent_memory_append_failed", "agent", label, "error", err)
			}
		}
	}, func(err error) {
		if isShutdownOrCanceled() {
			loggerFor(deliveryChat).Info("agent_memory_record_canceled", "agent", label)
			return
		}
		loggerFor(deliveryChat).Warn("agent_memory_record_failed", "agent", label, "error", err)
	})
}

func replyVerbatim(chat core.ChatContextInterface, reply func(string), label, text string) {
	replyBounded(chat, reply, label, verbatim(label, text))
}

func replyDirect(chat core.ChatContextInterface, reply func(string), label, text string) {
	replyBounded(chat, reply, label, text)
}

func replyBounded(chat core.ChatContextInterface, reply func(string), label, content string) {
	chunks := make(chan string, 10)
	framer := chat.NewChunkWriter(chunks)
	bounded := boundVerbatim(content, maxVerbatimBytes)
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
