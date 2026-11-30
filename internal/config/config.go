package config

import (
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/urfave/cli/v3"
)

type Configuration struct {
	Server  *ServerConfig
	Bot     *BotConfig
	Model   *ModelConfig
	Session *SessionConfig
	API     *APIConfig
	Agents  []AgentConfig
}

type ServerConfig struct {
	Nick        string
	Server      string
	Port        int
	Channel     string
	ChannelKey  string
	SSL         bool
	TLSInsecure bool
	SASLNick    string
	SASLPass    string
}

type BotConfig struct {
	Admins    []string
	Verbose   bool
	LogLevel  string // debug, info, warn, error
	LogFormat string // text, json
	Addressed bool
	Prompt    string
	Greeting  string
	OpWatcher bool
	Tools     []string
	// ToolDirs are directories /tools add may load new scripts or MCP configs from.
	ToolDirs           []string
	ShowThinkingAction bool
	ShowToolActions    bool
	URLWatcher         bool
	URLWatcherSilent   bool
	Sandbox            bool
	// Subagents enables the delegation tool. Children run in the background and reply later.
	Subagents bool
	// SubagentModel is the children's model; empty inherits the bot's.
	SubagentModel string
	// SubagentTimeout caps a child's run time, independent of the API timeout.
	SubagentTimeout time.Duration
	// SubagentMax and SubagentMaxPerChat cap concurrent children, total and per chat.
	// They limit cost, not access: anyone in the channel can trigger a spawn.
	SubagentMax        int
	SubagentMaxPerChat int
}

type ModelConfig struct {
	Model           string
	MaxTokens       int
	Temperature     float32
	TopP            float64 // 0 = provider default (0-1)
	TopK            int     // 0 = provider default (>= 0)
	MinP            float64 // 0 = provider default (0-1)
	PresencePenalty float64 // 0 = provider default (-2 to 2)
	ThinkingEffort  string  // off, dynamic, minimal, low, medium, high, xhigh, max, or a token budget
	Stream          bool    // true = streaming (default), false = non-streaming
}

type SessionConfig struct {
	ChunkMax   int
	MaxContext int
	TTL        time.Duration
	// Path is the SQLite conversation database; empty keeps them in memory.
	Path string
}

type APIConfig struct {
	Timeout        time.Duration
	OpenAIKey      string
	OpenAIURL      string
	AnthropicKey   string
	GeminiKey      string
	OllamaURL      string
	OllamaKey      string
	DeepSeekKey    string
	OpenRouterKey  string
	HuggingFaceKey string
}

// nonEmptyEnvSource implements cli.ValueSource and cli.EnvValueSource while
// treating empty environment variables as unset so they never mask YAML values
// or silently flip true-by-default boolean flags to false.
type nonEmptyEnvSource struct {
	key string
}

var (
	_ cli.ValueSource    = (*nonEmptyEnvSource)(nil)
	_ cli.EnvValueSource = (*nonEmptyEnvSource)(nil)
)

func (e *nonEmptyEnvSource) Lookup() (string, bool) {
	if v := os.Getenv(e.key); v != "" {
		return v, true
	}
	return "", false
}

func (e *nonEmptyEnvSource) IsFromEnv() bool { return true }
func (e *nonEmptyEnvSource) Key() string     { return e.key }
func (e *nonEmptyEnvSource) String() string  { return fmt.Sprintf("environment variable %q", e.key) }
func (e *nonEmptyEnvSource) GoString() string {
	return fmt.Sprintf("&nonEmptyEnvSource{key:%q}", e.key)
}

func envSrc(keys ...string) cli.ValueSourceChain {
	chain := cli.ValueSourceChain{Chain: make([]cli.ValueSource, 0, len(keys))}
	for _, k := range keys {
		chain.Chain = append(chain.Chain, &nonEmptyEnvSource{key: k})
	}
	return chain
}

func GetFlags() []cli.Flag {
	return []cli.Flag{
		// Config file
		&cli.StringFlag{Name: "config", Aliases: []string{"b"}, Usage: "use the named configuration file", Sources: envSrc("SOULSHACK_CONFIG")},

		// IRC Client Configuration
		&cli.StringFlag{Name: "nick", Aliases: []string{"n"}, Value: "soulshack", Usage: "bot's nickname on the irc server", Sources: envSrc("SOULSHACK_NICK")},
		&cli.StringFlag{Name: "server", Aliases: []string{"s"}, Value: "localhost", Usage: "irc server address", Sources: envSrc("SOULSHACK_SERVER")},
		&cli.BoolFlag{Name: "tls", Aliases: []string{"e"}, Usage: "enable TLS for the IRC connection", Sources: envSrc("SOULSHACK_TLS")},
		&cli.BoolFlag{Name: "tlsinsecure", Usage: "skip TLS certificate verification", Sources: envSrc("SOULSHACK_TLSINSECURE")},
		&cli.IntFlag{Name: "port", Aliases: []string{"p"}, Value: 6667, Usage: "irc server port", Sources: envSrc("SOULSHACK_PORT")},
		&cli.StringFlag{Name: "channel", Aliases: []string{"c"}, Usage: "irc channel to join", Sources: envSrc("SOULSHACK_CHANNEL")},
		&cli.StringFlag{Name: "channelkey", Usage: "channel key (password) for joining", Sources: envSrc("SOULSHACK_CHANNELKEY")},
		&cli.StringFlag{Name: "saslnick", Usage: "nick used for SASL", Sources: envSrc("SOULSHACK_SASLNICK")},
		&cli.StringFlag{Name: "saslpass", Usage: "password for SASL plain", Sources: envSrc("SOULSHACK_SASLPASS")},

		// Bot Configuration
		&cli.StringSliceFlag{Name: "admins", Aliases: []string{"A"}, Usage: "comma-separated admin hostmasks (case-insensitive; * and ? wildcards)", Sources: envSrc("SOULSHACK_ADMINS")},
		&cli.BoolFlag{Name: "verbose", Aliases: []string{"V"}, Usage: "enable verbose logging (shortcut for --loglevel=debug)", Sources: envSrc("SOULSHACK_VERBOSE")},
		&cli.StringFlag{Name: "loglevel", Value: "info", Usage: "log level: debug, info, warn, error", Sources: envSrc("SOULSHACK_LOGLEVEL")},
		&cli.StringFlag{Name: "logformat", Value: "text", Usage: "log format: text (colorized), json", Sources: envSrc("SOULSHACK_LOGFORMAT")},

		// API Configuration
		&cli.StringFlag{Name: "openaikey", Usage: "OpenAI API key", Sources: envSrc("SOULSHACK_OPENAIKEY")},
		&cli.StringFlag{Name: "openaiurl", Usage: "OpenAI API URL (for custom endpoints)", Sources: envSrc("SOULSHACK_OPENAIURL")},
		&cli.StringFlag{Name: "anthropickey", Usage: "Anthropic API key", Sources: envSrc("SOULSHACK_ANTHROPICKEY")},
		&cli.StringFlag{Name: "geminikey", Usage: "Google Gemini API key", Sources: envSrc("SOULSHACK_GEMINIKEY")},
		&cli.StringFlag{Name: "ollamaurl", Value: "http://localhost:11434", Usage: "Ollama API URL", Sources: envSrc("SOULSHACK_OLLAMAURL")},
		&cli.StringFlag{Name: "ollamakey", Usage: "Ollama API key (Bearer token for authentication)", Sources: envSrc("SOULSHACK_OLLAMAKEY")},
		&cli.StringFlag{Name: "deepseekkey", Usage: "DeepSeek API key", Sources: envSrc("SOULSHACK_DEEPSEEKKEY")},
		&cli.StringFlag{Name: "openrouterkey", Usage: "OpenRouter API key", Sources: envSrc("SOULSHACK_OPENROUTERKEY")},
		&cli.StringFlag{Name: "huggingfacekey", Usage: "Hugging Face API key", Sources: envSrc("SOULSHACK_HUGGINGFACEKEY")},
		&cli.IntFlag{Name: "maxtokens", Value: 16384, Usage: "maximum number of tokens to generate", Sources: envSrc("SOULSHACK_MAXTOKENS")},
		&cli.StringFlag{Name: "model", Value: "ollama/llama3.2", Usage: "model to be used for responses", Sources: envSrc("SOULSHACK_MODEL")},
		&cli.DurationFlag{Name: "apitimeout", Aliases: []string{"t"}, Value: time.Minute * 5, Usage: "timeout for each completion request", Sources: envSrc("SOULSHACK_APITIMEOUT")},
		&cli.FloatFlag{Name: "temperature", Value: 0.7, Usage: "temperature for the completion", Sources: envSrc("SOULSHACK_TEMPERATURE")},
		&cli.FloatFlag{Name: "topp", Value: 0, Usage: "nucleus sampling top_p, 0-1 (0 = provider default)", Sources: envSrc("SOULSHACK_TOPP")},
		&cli.IntFlag{Name: "topk", Value: 0, Usage: "sample from the k likeliest tokens (0 = provider default)", Sources: envSrc("SOULSHACK_TOPK")},
		&cli.FloatFlag{Name: "minp", Value: 0, Usage: "min-p sampling floor, 0-1 (0 = provider default)", Sources: envSrc("SOULSHACK_MINP")},
		&cli.FloatFlag{Name: "presencepenalty", Value: 0, Usage: "presence penalty, -2 to 2 (0 = provider default)", Sources: envSrc("SOULSHACK_PRESENCEPENALTY")},
		&cli.StringFlag{Name: "thinkingeffort", Value: "off", Usage: "thinking effort: off, dynamic, minimal, low, medium, high, xhigh, max, or a token budget", Sources: envSrc("SOULSHACK_THINKINGEFFORT")},
		&cli.BoolFlag{Name: "stream", Value: true, Usage: "enable streaming responses", Sources: envSrc("SOULSHACK_STREAM")},
		&cli.StringSliceFlag{Name: "tool", Usage: "tools to load (shell scripts, MCP server JSON files, or native tools like irc__op)", Sources: envSrc("SOULSHACK_TOOL")},
		&cli.StringSliceFlag{Name: "tooldir", Usage: "directories /tools add may load new tool scripts or MCP configs from (default: none; only native and already-configured tools can be added)", Sources: envSrc("SOULSHACK_TOOLDIR")},
		&cli.BoolFlag{Name: "showthinkingaction", Value: true, Usage: "show '[thinking]' IRC action when bot is reasoning", Sources: envSrc("SOULSHACK_SHOWTHINKINGACTION")},
		&cli.BoolFlag{Name: "showtoolactions", Value: true, Usage: "show '[calling toolname]' IRC actions when executing tools", Sources: envSrc("SOULSHACK_SHOWTOOLACTIONS")},
		&cli.BoolFlag{Name: "urlwatcher", Usage: "enable passive URL watching and analysis", Sources: envSrc("SOULSHACK_URLWATCHER")},
		&cli.BoolFlag{Name: "urlwatchersilent", Usage: "run URL watcher without sending a reply in chat; response is discarded", Sources: envSrc("SOULSHACK_URLWATCHERSILENT")},
		&cli.BoolFlag{Name: "sandbox", Value: true, Usage: "run shell/bash/MCP tools inside a platform sandbox (macOS sandbox-exec, Linux bubblewrap)", Sources: envSrc("SOULSHACK_SANDBOX")},

		// Subagents
		&cli.BoolFlag{Name: "subagents", Usage: "let the model delegate a task to a background child agent that reports back later", Sources: envSrc("SOULSHACK_SUBAGENTS")},
		&cli.StringFlag{Name: "subagentmodel", Usage: "model for child agents (empty: the bot's own model)", Sources: envSrc("SOULSHACK_SUBAGENTMODEL")},
		&cli.DurationFlag{Name: "subagenttimeout", Value: time.Minute * 15, Usage: "how long a child agent may run", Sources: envSrc("SOULSHACK_SUBAGENTTIMEOUT")},
		&cli.IntFlag{Name: "subagentmax", Value: 4, Usage: "maximum child agents running at once", Sources: envSrc("SOULSHACK_SUBAGENTMAX")},
		&cli.IntFlag{Name: "subagentmaxperchat", Value: 2, Usage: "maximum child agents running at once for one conversation", Sources: envSrc("SOULSHACK_SUBAGENTMAXPERCHAT")},

		// Timeouts and Behavior
		&cli.BoolFlag{Name: "addressed", Aliases: []string{"a"}, Value: true, Usage: "require bot be addressed by nick for response", Sources: envSrc("SOULSHACK_ADDRESSED")},
		&cli.DurationFlag{Name: "sessionduration", Aliases: []string{"S"}, Value: time.Minute * 10, Usage: "a conversation is forgotten after this duration of inactivity (default: 10m in memory, 0 with --sessiondb; 0 = no expiry)", Sources: envSrc("SOULSHACK_SESSIONDURATION")},
		&cli.IntFlag{Name: "maxcontext", Value: 0, Usage: "context budget a conversation's requests are compacted to stay within; older exchanges are summarized, not forgotten; refused below the least a turn always fits in (0 = unlimited)", Sources: envSrc("SOULSHACK_MAXCONTEXT")},
		&cli.StringFlag{Name: "sessiondb", Usage: "SQLite database that keeps conversations across restarts (empty: in memory)", Sources: envSrc("SOULSHACK_SESSIONDB")},
		&cli.IntFlag{Name: "chunkmax", Aliases: []string{"m"}, Value: 350, Usage: "maximum number of characters to send as a single message", Sources: envSrc("SOULSHACK_CHUNKMAX")},

		// Personality / Prompting
		&cli.StringFlag{Name: "greeting", Value: "hello.", Usage: "prompt to be used when the bot joins the channel", Sources: envSrc("SOULSHACK_GREETING")},
		&cli.BoolFlag{Name: "opwatcher", Usage: "respond when the bot is opped or deopped", Sources: envSrc("SOULSHACK_OPWATCHER")},
		&cli.StringFlag{Name: "prompt", Value: "you are a helpful chatbot. do not use caps. do not use emoji.", Usage: "initial system prompt", Sources: envSrc("SOULSHACK_PROMPT")},
	}
}

// NewConfiguration builds and validates a Configuration using CLI > Env > YAML > Default precedence.
func NewConfiguration(c *cli.Command) (*Configuration, error) {
	y := &yamlValues{}
	if configPath := c.String("config"); configPath != "" {
		var err error
		y, err = loadYAMLFile(configPath)
		if err != nil {
			return nil, err
		}
	}

	sessionDB := resolveString(c, "sessiondb", y.sessionDB)
	sessionDurationSet := c.IsSet("sessionduration") || y.sessionDuration != nil
	sessionTTL := resolveDuration(c, "sessionduration", y.sessionDuration)
	if sessionDB != "" && !sessionDurationSet {
		sessionTTL = 0
	}

	cfg := &Configuration{
		Server: &ServerConfig{
			Nick:        resolveString(c, "nick", y.nick),
			Server:      resolveString(c, "server", y.server),
			Port:        resolveInt(c, "port", y.port),
			Channel:     resolveString(c, "channel", y.channel),
			ChannelKey:  resolveString(c, "channelkey", y.channelKey),
			SSL:         resolveBool(c, "tls", y.tls),
			TLSInsecure: resolveBool(c, "tlsinsecure", y.tlsInsecure),
			SASLNick:    resolveString(c, "saslnick", y.saslNick),
			SASLPass:    resolveString(c, "saslpass", y.saslPass),
		},
		Bot: &BotConfig{
			Admins:             resolveStringSlice(c, "admins", y.admins, y.adminsSet),
			Verbose:            resolveBool(c, "verbose", y.verbose),
			LogLevel:           resolveString(c, "loglevel", y.logLevel),
			LogFormat:          resolveString(c, "logformat", y.logFormat),
			Addressed:          resolveBool(c, "addressed", y.addressed),
			Prompt:             resolveString(c, "prompt", y.prompt),
			Greeting:           resolveString(c, "greeting", y.greeting),
			OpWatcher:          resolveBool(c, "opwatcher", y.opWatcher),
			Tools:              resolveStringSlice(c, "tool", y.tools, y.toolsSet),
			ToolDirs:           resolveStringSlice(c, "tooldir", y.toolDirs, y.toolDirsSet),
			ShowThinkingAction: resolveBool(c, "showthinkingaction", y.showThinkingAction),
			ShowToolActions:    resolveBool(c, "showtoolactions", y.showToolActions),
			URLWatcher:         resolveBool(c, "urlwatcher", y.urlWatcher),
			URLWatcherSilent:   resolveBool(c, "urlwatchersilent", y.urlWatcherSilent),
			Sandbox:            resolveBool(c, "sandbox", y.sandbox),
			Subagents:          resolveBool(c, "subagents", y.subagents),
			SubagentModel:      resolveString(c, "subagentmodel", y.subagentModel),
			SubagentTimeout:    resolveDuration(c, "subagenttimeout", y.subagentTimeout),
			SubagentMax:        resolveInt(c, "subagentmax", y.subagentMax),
			SubagentMaxPerChat: resolveInt(c, "subagentmaxperchat", y.subagentMaxPerChat),
		},
		Model: &ModelConfig{
			Model:           resolveString(c, "model", y.model),
			MaxTokens:       resolveInt(c, "maxtokens", y.maxTokens),
			Temperature:     float32(resolveFloat(c, "temperature", y.temperature)),
			TopP:            resolveFloat(c, "topp", y.topP),
			TopK:            resolveInt(c, "topk", y.topK),
			MinP:            resolveFloat(c, "minp", y.minP),
			PresencePenalty: resolveFloat(c, "presencepenalty", y.presencePenalty),
			ThinkingEffort:  resolveString(c, "thinkingeffort", y.thinkingEffort),
			Stream:          resolveBool(c, "stream", y.stream),
		},
		Session: &SessionConfig{
			ChunkMax:   resolveInt(c, "chunkmax", y.chunkMax),
			MaxContext: resolveInt(c, "maxcontext", y.maxContext),
			TTL:        sessionTTL,
			Path:       sessionDB,
		},
		API: &APIConfig{
			Timeout:        resolveDuration(c, "apitimeout", y.apiTimeout),
			OpenAIKey:      resolveString(c, "openaikey", y.openAIKey),
			OpenAIURL:      resolveString(c, "openaiurl", y.openAIURL),
			AnthropicKey:   resolveString(c, "anthropickey", y.anthropicKey),
			GeminiKey:      resolveString(c, "geminikey", y.geminiKey),
			OllamaURL:      resolveString(c, "ollamaurl", y.ollamaURL),
			OllamaKey:      resolveString(c, "ollamakey", y.ollamaKey),
			DeepSeekKey:    resolveString(c, "deepseekkey", y.deepSeekKey),
			OpenRouterKey:  resolveString(c, "openrouterkey", y.openRouterKey),
			HuggingFaceKey: resolveString(c, "huggingfacekey", y.huggingFaceKey),
		},
		Agents: cloneAgents(y.agents),
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func resolveString(c *cli.Command, name string, yamlVal *string) string {
	if c.IsSet(name) {
		return c.String(name)
	}
	if yamlVal != nil {
		return *yamlVal
	}
	return c.String(name)
}

func resolveBool(c *cli.Command, name string, yamlVal *bool) bool {
	if c.IsSet(name) {
		return c.Bool(name)
	}
	if yamlVal != nil {
		return *yamlVal
	}
	return c.Bool(name)
}

func resolveInt(c *cli.Command, name string, yamlVal *int) int {
	if c.IsSet(name) {
		return c.Int(name)
	}
	if yamlVal != nil {
		return *yamlVal
	}
	return c.Int(name)
}

func resolveFloat(c *cli.Command, name string, yamlVal *float64) float64 {
	if c.IsSet(name) {
		return c.Float(name)
	}
	if yamlVal != nil {
		return *yamlVal
	}
	return c.Float(name)
}

func resolveDuration(c *cli.Command, name string, yamlVal *time.Duration) time.Duration {
	if c.IsSet(name) {
		return c.Duration(name)
	}
	if yamlVal != nil {
		return *yamlVal
	}
	return c.Duration(name)
}

func resolveStringSlice(c *cli.Command, name string, yamlVal []string, yamlSet bool) []string {
	if c.IsSet(name) {
		return slices.Clone(c.StringSlice(name))
	}
	if yamlSet {
		return slices.Clone(yamlVal)
	}
	return slices.Clone(c.StringSlice(name))
}
