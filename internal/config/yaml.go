package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// yamlValues holds optional values parsed from a YAML configuration file.
// Nil pointers indicate fields not present (or explicitly null) in YAML.
type yamlValues struct {
	// Server
	nick        *string
	server      *string
	port        *int
	channel     *string
	channelKey  *string
	tls         *bool
	tlsInsecure *bool
	saslNick    *string
	saslPass    *string

	// Bot
	admins             []string
	adminsSet          bool
	verbose            *bool
	logLevel           *string
	logFormat          *string
	addressed          *bool
	prompt             *string
	greeting           *string
	tools              []string
	toolsSet           bool
	toolDirs           []string
	toolDirsSet        bool
	showThinkingAction *bool
	showToolActions    *bool
	sandbox            *bool
	subagents          *bool
	subagentModel      *string
	subagentTimeout    *time.Duration
	subagentMax        *int
	subagentMaxPerChat *int

	// Model
	model           *string
	maxTokens       *int
	temperature     *float64
	topP            *float64
	topK            *int
	minP            *float64
	presencePenalty *float64
	thinkingEffort  *string
	stream          *bool

	// Session
	chunkMax        *int
	maxContext      *int
	sessionDuration *time.Duration
	sessionDB       *string

	// API
	apiTimeout     *time.Duration
	openAIKey      *string
	openAIURL      *string
	anthropicKey   *string
	geminiKey      *string
	ollamaURL      *string
	ollamaKey      *string
	deepSeekKey    *string
	openRouterKey  *string
	huggingFaceKey *string

	// Agents (in YAML declaration order)
	agents []AgentConfig

	seen map[string]int // canonical key -> first line number
}

// ResolveConfigPath returns the config file path from CLI arguments or
// SOULSHACK_CONFIG, enforcing CLI (--config, --config=..., -b, -b=...) > env.
func ResolveConfigPath(args []string) string {
	return getConfigPath(args, os.Getenv)
}

func getConfigPath(args []string, getenv func(string) string) string {
	var cliPath string
	cliSet := false

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		switch {
		case arg == "--config" || arg == "-b":
			if i+1 < len(args) {
				i++
				cliPath = args[i]
				cliSet = true
			}
		case strings.HasPrefix(arg, "--config="):
			cliPath = strings.TrimPrefix(arg, "--config=")
			cliSet = true
		case strings.HasPrefix(arg, "-b="):
			cliPath = strings.TrimPrefix(arg, "-b=")
			cliSet = true
		}
	}

	if cliSet {
		return cliPath
	}
	if getenv != nil {
		return getenv("SOULSHACK_CONFIG")
	}
	return ""
}

func loadYAMLFile(path string) (*yamlValues, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config file %q: %w", path, err)
	}
	vals, err := parseYAML(data)
	if err != nil {
		return nil, fmt.Errorf("parse config file %q: %w", path, err)
	}
	return vals, nil
}

func parseYAML(data []byte) (*yamlValues, error) {
	vals := &yamlValues{seen: make(map[string]int)}
	if len(bytes.TrimSpace(data)) == 0 {
		return vals, nil
	}

	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return vals, nil
		}
		return nil, err
	}

	// Reject multi-document streams with extra content.
	var extra yaml.Node
	if err := dec.Decode(&extra); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	} else if err == nil {
		return nil, fmt.Errorf("line %d: multiple YAML documents are not supported", extra.Line)
	}

	if doc.Kind == 0 || len(doc.Content) == 0 {
		return vals, nil
	}
	root := doc.Content[0]
	if isYAMLNull(root) {
		return vals, nil
	}
	if root.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("line %d: top-level YAML value must be a mapping", root.Line)
	}

	if err := vals.parseRootMapping(root); err != nil {
		return nil, err
	}
	return vals, nil
}

func unwrapAlias(n *yaml.Node) *yaml.Node {
	for n != nil && n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	return n
}

func isYAMLNull(n *yaml.Node) bool {
	n = unwrapAlias(n)
	return n == nil || (n.Kind == yaml.ScalarNode && n.Tag == "!!null")
}

func (y *yamlValues) markSeen(canonical string, line int) error {
	if prev, exists := y.seen[canonical]; exists {
		return fmt.Errorf("line %d: duplicate setting %q (already set on line %d)", line, canonical, prev)
	}
	y.seen[canonical] = line
	return nil
}

func (y *yamlValues) parseRootMapping(root *yaml.Node) error {
	localSeen := make(map[string]int)
	for i := 0; i < len(root.Content); i += 2 {
		kNode, vNode := unwrapAlias(root.Content[i]), unwrapAlias(root.Content[i+1])
		if kNode.Kind != yaml.ScalarNode || kNode.Tag != "!!str" {
			return fmt.Errorf("line %d: YAML key must be a string", kNode.Line)
		}
		key := kNode.Value
		if prev, dup := localSeen[key]; dup {
			return fmt.Errorf("line %d: duplicate key %q (already seen on line %d)", kNode.Line, key, prev)
		}
		localSeen[key] = kNode.Line

		// Handle nested sections (server and model may also be flat scalars).
		if vNode.Kind == yaml.MappingNode {
			switch key {
			case "server":
				if err := y.parseSection(key, vNode, y.applyServerKey); err != nil {
					return err
				}
				continue
			case "bot":
				if err := y.parseSection(key, vNode, y.applyBotKey); err != nil {
					return err
				}
				continue
			case "model":
				if err := y.parseSection(key, vNode, y.applyModelKey); err != nil {
					return err
				}
				continue
			case "session":
				if err := y.parseSection(key, vNode, y.applySessionKey); err != nil {
					return err
				}
				continue
			case "api":
				if err := y.parseSection(key, vNode, y.applyAPIKey); err != nil {
					return err
				}
				continue
			case "agents":
				if err := y.parseAgentsSection(vNode); err != nil {
					return err
				}
				continue
			}
		}

		// Handle null or non-mapping values for section-only keys.
		switch key {
		case "bot", "session", "api", "agents":
			if isYAMLNull(vNode) {
				continue
			}
			return fmt.Errorf("line %d: %q must be a mapping", vNode.Line, key)
		}

		if err := y.applyFlatKey(key, vNode); err != nil {
			return err
		}
	}
	return nil
}

func (y *yamlValues) parseSection(section string, m *yaml.Node, apply func(key string, v *yaml.Node) error) error {
	localSeen := make(map[string]int)
	for i := 0; i < len(m.Content); i += 2 {
		kNode, vNode := unwrapAlias(m.Content[i]), unwrapAlias(m.Content[i+1])
		if kNode.Kind != yaml.ScalarNode || kNode.Tag != "!!str" {
			return fmt.Errorf("line %d: YAML key in section %q must be a string", kNode.Line, section)
		}
		key := kNode.Value
		if prev, dup := localSeen[key]; dup {
			return fmt.Errorf("line %d: duplicate key %q in section %q (already seen on line %d)", kNode.Line, key, section, prev)
		}
		localSeen[key] = kNode.Line

		if err := apply(key, vNode); err != nil {
			return err
		}
	}
	return nil
}

func (y *yamlValues) applyServerKey(key string, v *yaml.Node) error {
	switch key {
	case "nick":
		return y.setString("nick", &y.nick, v)
	case "server":
		return y.setString("server", &y.server, v)
	case "port":
		return y.setInt("port", &y.port, v)
	case "channel":
		return y.setString("channel", &y.channel, v)
	case "channelkey":
		return y.setString("channelkey", &y.channelKey, v)
	case "tls", "ssl":
		return y.setBool("tls", &y.tls, v)
	case "tlsinsecure":
		return y.setBool("tlsinsecure", &y.tlsInsecure, v)
	case "saslnick":
		return y.setString("saslnick", &y.saslNick, v)
	case "saslpass":
		return y.setString("saslpass", &y.saslPass, v)
	default:
		return fmt.Errorf("line %d: unknown key %q in section %q", v.Line, key, "server")
	}
}

func (y *yamlValues) applyBotKey(key string, v *yaml.Node) error {
	switch key {
	case "admins":
		return y.setStringSlice("admins", &y.admins, &y.adminsSet, v)
	case "verbose":
		return y.setBool("verbose", &y.verbose, v)
	case "loglevel":
		return y.setString("loglevel", &y.logLevel, v)
	case "logformat":
		return y.setString("logformat", &y.logFormat, v)
	case "addressed":
		return y.setBool("addressed", &y.addressed, v)
	case "prompt":
		return y.setString("prompt", &y.prompt, v)
	case "greeting":
		return y.setString("greeting", &y.greeting, v)
	case "tool", "tools":
		return y.setStringSlice("tool", &y.tools, &y.toolsSet, v)
	case "tooldir", "tooldirs":
		return y.setStringSlice("tooldir", &y.toolDirs, &y.toolDirsSet, v)
	case "showthinkingaction":
		return y.setBool("showthinkingaction", &y.showThinkingAction, v)
	case "showtoolactions":
		return y.setBool("showtoolactions", &y.showToolActions, v)
	case "sandbox":
		return y.setBool("sandbox", &y.sandbox, v)
	case "subagents":
		return y.setBool("subagents", &y.subagents, v)
	case "subagentmodel":
		return y.setString("subagentmodel", &y.subagentModel, v)
	case "subagenttimeout":
		return y.setDuration("subagenttimeout", &y.subagentTimeout, v)
	case "subagentmax":
		return y.setInt("subagentmax", &y.subagentMax, v)
	case "subagentmaxperchat":
		return y.setInt("subagentmaxperchat", &y.subagentMaxPerChat, v)
	default:
		return fmt.Errorf("line %d: unknown key %q in section %q", v.Line, key, "bot")
	}
}

func (y *yamlValues) applyModelKey(key string, v *yaml.Node) error {
	switch key {
	case "model":
		return y.setString("model", &y.model, v)
	case "maxtokens":
		return y.setOptionalInt("maxtokens", &y.maxTokens, v)
	case "temperature":
		return y.setFloat("temperature", &y.temperature, v)
	case "topp", "top_p":
		return y.setOptionalFloat("topp", &y.topP, v)
	case "topk", "top_k":
		return y.setOptionalInt("topk", &y.topK, v)
	case "minp", "min_p":
		return y.setOptionalFloat("minp", &y.minP, v)
	case "presencepenalty", "presence_penalty":
		return y.setOptionalFloat("presencepenalty", &y.presencePenalty, v)
	case "effort", "thinkingeffort", "thinking_effort":
		return y.setString("effort", &y.thinkingEffort, v)
	case "stream":
		return y.setBool("stream", &y.stream, v)
	default:
		return fmt.Errorf("line %d: unknown key %q in section %q", v.Line, key, "model")
	}
}

func (y *yamlValues) applySessionKey(key string, v *yaml.Node) error {
	switch key {
	case "chunkmax":
		return y.setInt("chunkmax", &y.chunkMax, v)
	case "maxcontext":
		return y.setInt("maxcontext", &y.maxContext, v)
	case "sessionduration", "ttl":
		return y.setOptionalDuration("sessionduration", &y.sessionDuration, v)
	case "sessiondb", "path":
		return y.setString("sessiondb", &y.sessionDB, v)
	default:
		return fmt.Errorf("line %d: unknown key %q in section %q", v.Line, key, "session")
	}
}

func (y *yamlValues) applyAPIKey(key string, v *yaml.Node) error {
	switch key {
	case "apitimeout", "timeout":
		return y.setDuration("apitimeout", &y.apiTimeout, v)
	case "openaikey":
		return y.setString("openaikey", &y.openAIKey, v)
	case "openaiurl":
		return y.setString("openaiurl", &y.openAIURL, v)
	case "anthropickey":
		return y.setString("anthropickey", &y.anthropicKey, v)
	case "geminikey":
		return y.setString("geminikey", &y.geminiKey, v)
	case "ollamaurl":
		return y.setString("ollamaurl", &y.ollamaURL, v)
	case "ollamakey":
		return y.setString("ollamakey", &y.ollamaKey, v)
	case "deepseekkey":
		return y.setString("deepseekkey", &y.deepSeekKey, v)
	case "openrouterkey":
		return y.setString("openrouterkey", &y.openRouterKey, v)
	case "huggingfacekey":
		return y.setString("huggingfacekey", &y.huggingFaceKey, v)
	default:
		return fmt.Errorf("line %d: unknown key %q in section %q", v.Line, key, "api")
	}
}

func (y *yamlValues) applyFlatKey(key string, v *yaml.Node) error {
	switch key {
	// Server
	case "nick":
		return y.setString("nick", &y.nick, v)
	case "server":
		return y.setString("server", &y.server, v)
	case "port":
		return y.setInt("port", &y.port, v)
	case "channel":
		return y.setString("channel", &y.channel, v)
	case "channelkey":
		return y.setString("channelkey", &y.channelKey, v)
	case "tls":
		return y.setBool("tls", &y.tls, v)
	case "tlsinsecure":
		return y.setBool("tlsinsecure", &y.tlsInsecure, v)
	case "saslnick":
		return y.setString("saslnick", &y.saslNick, v)
	case "saslpass":
		return y.setString("saslpass", &y.saslPass, v)

	// Bot
	case "admins":
		return y.setStringSlice("admins", &y.admins, &y.adminsSet, v)
	case "verbose":
		return y.setBool("verbose", &y.verbose, v)
	case "loglevel":
		return y.setString("loglevel", &y.logLevel, v)
	case "logformat":
		return y.setString("logformat", &y.logFormat, v)
	case "addressed":
		return y.setBool("addressed", &y.addressed, v)
	case "prompt":
		return y.setString("prompt", &y.prompt, v)
	case "greeting":
		return y.setString("greeting", &y.greeting, v)
	case "tool", "tools":
		return y.setStringSlice("tool", &y.tools, &y.toolsSet, v)
	case "tooldir", "tooldirs":
		return y.setStringSlice("tooldir", &y.toolDirs, &y.toolDirsSet, v)
	case "showthinkingaction":
		return y.setBool("showthinkingaction", &y.showThinkingAction, v)
	case "showtoolactions":
		return y.setBool("showtoolactions", &y.showToolActions, v)
	case "sandbox":
		return y.setBool("sandbox", &y.sandbox, v)
	case "subagents":
		return y.setBool("subagents", &y.subagents, v)
	case "subagentmodel":
		return y.setString("subagentmodel", &y.subagentModel, v)
	case "subagenttimeout":
		return y.setDuration("subagenttimeout", &y.subagentTimeout, v)
	case "subagentmax":
		return y.setInt("subagentmax", &y.subagentMax, v)
	case "subagentmaxperchat":
		return y.setInt("subagentmaxperchat", &y.subagentMaxPerChat, v)

	// Model
	case "model":
		return y.setString("model", &y.model, v)
	case "maxtokens":
		return y.setOptionalInt("maxtokens", &y.maxTokens, v)
	case "temperature":
		return y.setFloat("temperature", &y.temperature, v)
	case "topp", "top_p":
		return y.setOptionalFloat("topp", &y.topP, v)
	case "topk", "top_k":
		return y.setOptionalInt("topk", &y.topK, v)
	case "minp", "min_p":
		return y.setOptionalFloat("minp", &y.minP, v)
	case "presencepenalty", "presence_penalty":
		return y.setOptionalFloat("presencepenalty", &y.presencePenalty, v)
	case "effort", "thinkingeffort", "thinking_effort":
		return y.setString("effort", &y.thinkingEffort, v)
	case "stream":
		return y.setBool("stream", &y.stream, v)

	// Session
	case "chunkmax":
		return y.setInt("chunkmax", &y.chunkMax, v)
	case "maxcontext":
		return y.setInt("maxcontext", &y.maxContext, v)
	case "sessionduration":
		return y.setOptionalDuration("sessionduration", &y.sessionDuration, v)
	case "sessiondb":
		return y.setString("sessiondb", &y.sessionDB, v)

	// API
	case "apitimeout":
		return y.setDuration("apitimeout", &y.apiTimeout, v)
	case "openaikey":
		return y.setString("openaikey", &y.openAIKey, v)
	case "openaiurl":
		return y.setString("openaiurl", &y.openAIURL, v)
	case "anthropickey":
		return y.setString("anthropickey", &y.anthropicKey, v)
	case "geminikey":
		return y.setString("geminikey", &y.geminiKey, v)
	case "ollamaurl":
		return y.setString("ollamaurl", &y.ollamaURL, v)
	case "ollamakey":
		return y.setString("ollamakey", &y.ollamaKey, v)
	case "deepseekkey":
		return y.setString("deepseekkey", &y.deepSeekKey, v)
	case "openrouterkey":
		return y.setString("openrouterkey", &y.openRouterKey, v)
	case "huggingfacekey":
		return y.setString("huggingfacekey", &y.huggingFaceKey, v)

	default:
		return fmt.Errorf("line %d: unknown configuration key %q", v.Line, key)
	}
}

func (y *yamlValues) setString(canonical string, dst **string, v *yaml.Node) error {
	if isYAMLNull(v) {
		return nil
	}
	if err := y.markSeen(canonical, v.Line); err != nil {
		return err
	}
	if v.Kind != yaml.ScalarNode {
		return fmt.Errorf("line %d: %q must be a scalar string", v.Line, canonical)
	}
	var s string
	if err := v.Decode(&s); err != nil {
		return fmt.Errorf("line %d: invalid string for %q: %w", v.Line, canonical, err)
	}
	*dst = &s
	return nil
}

func (y *yamlValues) setBool(canonical string, dst **bool, v *yaml.Node) error {
	if isYAMLNull(v) {
		return nil
	}
	if err := y.markSeen(canonical, v.Line); err != nil {
		return err
	}
	if v.Kind != yaml.ScalarNode || v.Tag != "!!bool" {
		return fmt.Errorf("line %d: %q must be a boolean", v.Line, canonical)
	}
	var b bool
	if err := v.Decode(&b); err != nil {
		return fmt.Errorf("line %d: invalid boolean for %q: %w", v.Line, canonical, err)
	}
	*dst = &b
	return nil
}

func (y *yamlValues) setInt(canonical string, dst **int, v *yaml.Node) error {
	if isYAMLNull(v) {
		return nil
	}
	if err := y.markSeen(canonical, v.Line); err != nil {
		return err
	}
	if v.Kind != yaml.ScalarNode || v.Tag != "!!int" {
		return fmt.Errorf("line %d: %q must be an integer", v.Line, canonical)
	}
	var n int
	if err := v.Decode(&n); err != nil {
		return fmt.Errorf("line %d: invalid integer for %q: %w", v.Line, canonical, err)
	}
	*dst = &n
	return nil
}

func (y *yamlValues) setOptionalInt(canonical string, dst **int, v *yaml.Node) error {
	if isYAMLNull(v) {
		return nil
	}
	if err := y.markSeen(canonical, v.Line); err != nil {
		return err
	}
	n, _, err := decodeOptionalZeroInt(canonical, v)
	if err != nil {
		return err
	}
	*dst = &n
	return nil
}

func (y *yamlValues) setFloat(canonical string, dst **float64, v *yaml.Node) error {
	if isYAMLNull(v) {
		return nil
	}
	if err := y.markSeen(canonical, v.Line); err != nil {
		return err
	}
	if v.Kind != yaml.ScalarNode || (v.Tag != "!!float" && v.Tag != "!!int") {
		return fmt.Errorf("line %d: %q must be a number", v.Line, canonical)
	}
	var f float64
	if err := v.Decode(&f); err != nil {
		return fmt.Errorf("line %d: invalid number for %q: %w", v.Line, canonical, err)
	}
	*dst = &f
	return nil
}

func (y *yamlValues) setOptionalFloat(canonical string, dst **float64, v *yaml.Node) error {
	if isYAMLNull(v) {
		return nil
	}
	if err := y.markSeen(canonical, v.Line); err != nil {
		return err
	}
	f, _, err := decodeOptionalZeroFloat(canonical, v)
	if err != nil {
		return err
	}
	*dst = &f
	return nil
}

func (y *yamlValues) setDuration(canonical string, dst **time.Duration, v *yaml.Node) error {
	if isYAMLNull(v) {
		return nil
	}
	if err := y.markSeen(canonical, v.Line); err != nil {
		return err
	}
	if v.Kind != yaml.ScalarNode {
		return fmt.Errorf("line %d: %q must be a duration", v.Line, canonical)
	}
	if v.Tag == "!!int" && v.Value == "0" {
		d := time.Duration(0)
		*dst = &d
		return nil
	}
	if v.Tag != "!!str" {
		return fmt.Errorf("line %d: %q must be a duration string (e.g. 10m, 5s, 0s)", v.Line, canonical)
	}
	d, err := time.ParseDuration(v.Value)
	if err != nil {
		return fmt.Errorf("line %d: invalid duration for %q: %w", v.Line, canonical, err)
	}
	*dst = &d
	return nil
}

func (y *yamlValues) setOptionalDuration(canonical string, dst **time.Duration, v *yaml.Node) error {
	if isYAMLNull(v) {
		return nil
	}
	if err := y.markSeen(canonical, v.Line); err != nil {
		return err
	}
	if v.Kind != yaml.ScalarNode {
		return fmt.Errorf("line %d: %q must be a duration", v.Line, canonical)
	}
	if v.Tag == "!!int" && v.Value == "0" {
		d := time.Duration(0)
		*dst = &d
		return nil
	}
	if v.Tag != "!!str" {
		return fmt.Errorf("line %d: %q must be a duration string (e.g. 10m, 5s, off)", v.Line, canonical)
	}
	d, err := ParseOptionalDuration(v.Value)
	if err != nil {
		return fmt.Errorf("line %d: invalid duration for %q: %w", v.Line, canonical, err)
	}
	*dst = &d
	return nil
}

func (y *yamlValues) setStringSlice(canonical string, dst *[]string, set *bool, v *yaml.Node) error {
	if isYAMLNull(v) {
		return nil
	}
	if err := y.markSeen(canonical, v.Line); err != nil {
		return err
	}
	switch v.Kind {
	case yaml.SequenceNode:
		items := make([]string, 0, len(v.Content))
		for _, rawElem := range v.Content {
			elem := unwrapAlias(rawElem)
			if isYAMLNull(elem) {
				return fmt.Errorf("line %d: %q cannot contain null entries", elem.Line, canonical)
			}
			if elem.Kind != yaml.ScalarNode {
				return fmt.Errorf("line %d: %q entries must be strings", elem.Line, canonical)
			}
			var s string
			if err := elem.Decode(&s); err != nil {
				return fmt.Errorf("line %d: invalid entry in %q: %w", elem.Line, canonical, err)
			}
			items = append(items, s)
		}
		*dst = items
		*set = true
		return nil
	case yaml.ScalarNode:
		var s string
		if err := v.Decode(&s); err != nil {
			return fmt.Errorf("line %d: invalid value for %q: %w", v.Line, canonical, err)
		}
		// A scalar is comma-separated, as the matching CLI flag and environment
		// variable are; YAML list syntax keeps commas inside an item. Empty
		// entries are preserved so Validate() rejects blanks and trailing commas
		// uniformly across CLI, env, and YAML.
		*dst = splitCommaScalar(s)
		*set = true
		return nil
	default:
		return fmt.Errorf("line %d: %q must be a list of strings", v.Line, canonical)
	}
}

func (y *yamlValues) parseAgentsSection(m *yaml.Node) error {
	if err := y.markSeen("agents", m.Line); err != nil {
		return err
	}
	seenLower := make(map[string]int, len(m.Content)/2)
	agents := make([]AgentConfig, 0, len(m.Content)/2)
	for i := 0; i < len(m.Content); i += 2 {
		kNode, vNode := unwrapAlias(m.Content[i]), unwrapAlias(m.Content[i+1])
		if kNode.Kind != yaml.ScalarNode || kNode.Tag != "!!str" {
			return fmt.Errorf("line %d: agent name in section \"agents\" must be a string", kNode.Line)
		}
		name := kNode.Value
		lower := strings.ToLower(name)
		if prev, dup := seenLower[lower]; dup {
			return fmt.Errorf("line %d: duplicate agent %q (already defined on line %d)", kNode.Line, name, prev)
		}
		seenLower[lower] = kNode.Line

		agent, err := parseAgentNode(name, vNode)
		if err != nil {
			return err
		}
		agents = append(agents, agent)
	}
	y.agents = agents
	return nil
}

func parseAgentNode(name string, m *yaml.Node) (AgentConfig, error) {
	agent := AgentConfig{Name: name}
	if isYAMLNull(m) {
		return agent, nil
	}
	if m.Kind != yaml.MappingNode {
		return AgentConfig{}, fmt.Errorf("line %d: agent %q must be a mapping", m.Line, name)
	}

	localSeen := make(map[string]int, len(m.Content)/2)
	seen := make(map[string]int, len(m.Content)/2)
	mark := func(canonical string, line int) error {
		if prev, dup := seen[canonical]; dup {
			return fmt.Errorf("line %d: duplicate setting %q in agent %q (already set on line %d)", line, canonical, name, prev)
		}
		seen[canonical] = line
		return nil
	}

	for i := 0; i < len(m.Content); i += 2 {
		kNode, vNode := unwrapAlias(m.Content[i]), unwrapAlias(m.Content[i+1])
		if kNode.Kind != yaml.ScalarNode || kNode.Tag != "!!str" {
			return AgentConfig{}, fmt.Errorf("line %d: YAML key in agent %q must be a string", kNode.Line, name)
		}
		key := kNode.Value
		if prev, dup := localSeen[key]; dup {
			return AgentConfig{}, fmt.Errorf("line %d: duplicate key %q in agent %q (already seen on line %d)", kNode.Line, key, name, prev)
		}
		localSeen[key] = kNode.Line

		switch key {
		case "description":
			if s, ok, err := decodeOptionalString("description", vNode); err != nil {
				return AgentConfig{}, err
			} else if ok {
				if err := mark("description", kNode.Line); err != nil {
					return AgentConfig{}, err
				}
				agent.Description = s
			}
		case "model":
			if s, ok, err := decodeOptionalString("model", vNode); err != nil {
				return AgentConfig{}, err
			} else if ok {
				if err := mark("model", kNode.Line); err != nil {
					return AgentConfig{}, err
				}
				agent.Model = s
			}
		case "prompt":
			if s, ok, err := decodeOptionalString("prompt", vNode); err != nil {
				return AgentConfig{}, err
			} else if ok {
				if err := mark("prompt", kNode.Line); err != nil {
					return AgentConfig{}, err
				}
				agent.Prompt = s
			}
		case "effort", "thinking_effort", "thinkingeffort":
			if s, ok, err := decodeOptionalString("effort", vNode); err != nil {
				return AgentConfig{}, err
			} else if ok {
				if err := mark("effort", kNode.Line); err != nil {
					return AgentConfig{}, err
				}
				agent.ThinkingEffort = s
			}
		case "max_tokens", "maxtokens":
			if n, ok, err := decodeOptionalZeroInt("max_tokens", vNode); err != nil {
				return AgentConfig{}, err
			} else if ok {
				if err := mark("max_tokens", kNode.Line); err != nil {
					return AgentConfig{}, err
				}
				agent.MaxTokens = n
			}
		case "temperature":
			if f, ok, err := decodeOptionalFloat("temperature", vNode); err != nil {
				return AgentConfig{}, err
			} else if ok {
				if err := mark("temperature", kNode.Line); err != nil {
					return AgentConfig{}, err
				}
				v := float32(f)
				agent.Temperature = &v
			}
		case "top_p", "topp":
			if f, ok, err := decodeOptionalZeroFloat("top_p", vNode); err != nil {
				return AgentConfig{}, err
			} else if ok {
				if err := mark("top_p", kNode.Line); err != nil {
					return AgentConfig{}, err
				}
				v := f
				agent.TopP = &v
			}
		case "top_k", "topk":
			if n, ok, err := decodeOptionalZeroInt("top_k", vNode); err != nil {
				return AgentConfig{}, err
			} else if ok {
				if err := mark("top_k", kNode.Line); err != nil {
					return AgentConfig{}, err
				}
				v := n
				agent.TopK = &v
			}
		case "min_p", "minp":
			if f, ok, err := decodeOptionalZeroFloat("min_p", vNode); err != nil {
				return AgentConfig{}, err
			} else if ok {
				if err := mark("min_p", kNode.Line); err != nil {
					return AgentConfig{}, err
				}
				v := f
				agent.MinP = &v
			}
		case "presence_penalty", "presencepenalty":
			if f, ok, err := decodeOptionalZeroFloat("presence_penalty", vNode); err != nil {
				return AgentConfig{}, err
			} else if ok {
				if err := mark("presence_penalty", kNode.Line); err != nil {
					return AgentConfig{}, err
				}
				v := f
				agent.PresencePenalty = &v
			}
		case "tools":
			if items, ok, err := decodeOptionalStringSlice("tools", vNode); err != nil {
				return AgentConfig{}, err
			} else if ok {
				if err := mark("tools", kNode.Line); err != nil {
					return AgentConfig{}, err
				}
				agent.Tools = items
			}
		case "timeout":
			if d, ok, err := decodeOptionalDuration("timeout", vNode); err != nil {
				return AgentConfig{}, err
			} else if ok {
				if err := mark("timeout", kNode.Line); err != nil {
					return AgentConfig{}, err
				}
				agent.Timeout = d
			}
		case "max_concurrent":
			if n, ok, err := decodeOptionalInt("max_concurrent", vNode); err != nil {
				return AgentConfig{}, err
			} else if ok {
				if err := mark("max_concurrent", kNode.Line); err != nil {
					return AgentConfig{}, err
				}
				agent.MaxConcurrent = n
			}
		case "rate_limit":
			if isYAMLNull(vNode) {
				continue
			}
			if prev, dup := seen["rate_limit"]; dup {
				return AgentConfig{}, fmt.Errorf("line %d: duplicate setting \"rate_limit\" in agent %q (already set on line %d)", kNode.Line, name, prev)
			}
			if prev, dup := seen["rate_burst"]; dup {
				return AgentConfig{}, fmt.Errorf("line %d: \"rate_limit\" conflicts with \"rate_burst\" in agent %q (set on line %d)", kNode.Line, name, prev)
			}
			if prev, dup := seen["rate_interval"]; dup {
				return AgentConfig{}, fmt.Errorf("line %d: \"rate_limit\" conflicts with \"rate_interval\" in agent %q (set on line %d)", kNode.Line, name, prev)
			}
			if vNode.Kind != yaml.ScalarNode || vNode.Tag != "!!str" {
				return AgentConfig{}, fmt.Errorf("line %d: \"rate_limit\" must be a string (e.g. 4/8s)", vNode.Line)
			}
			var raw string
			if err := vNode.Decode(&raw); err != nil {
				return AgentConfig{}, fmt.Errorf("line %d: invalid string for \"rate_limit\": %w", vNode.Line, err)
			}
			burst, interval, err := ParseRateLimit(raw)
			if err != nil {
				return AgentConfig{}, fmt.Errorf("line %d: %w", vNode.Line, err)
			}
			seen["rate_limit"] = kNode.Line
			seen["rate_burst"] = kNode.Line
			seen["rate_interval"] = kNode.Line
			agent.RateBurst = burst
			agent.RateInterval = interval
		case "rate_burst":
			if n, ok, err := decodeOptionalInt("rate_burst", vNode); err != nil {
				return AgentConfig{}, err
			} else if ok {
				if prev, dup := seen["rate_limit"]; dup {
					return AgentConfig{}, fmt.Errorf("line %d: \"rate_burst\" conflicts with \"rate_limit\" in agent %q (set on line %d)", kNode.Line, name, prev)
				}
				if err := mark("rate_burst", kNode.Line); err != nil {
					return AgentConfig{}, err
				}
				if n == 0 {
					return AgentConfig{}, fmt.Errorf("line %d: \"rate_burst\" must be positive; omit it for the default (the rate limit cannot be disabled)", kNode.Line)
				}
				agent.RateBurst = n
			}
		case "rate_interval":
			if d, ok, err := decodeOptionalDuration("rate_interval", vNode); err != nil {
				return AgentConfig{}, err
			} else if ok {
				if prev, dup := seen["rate_limit"]; dup {
					return AgentConfig{}, fmt.Errorf("line %d: \"rate_interval\" conflicts with \"rate_limit\" in agent %q (set on line %d)", kNode.Line, name, prev)
				}
				if err := mark("rate_interval", kNode.Line); err != nil {
					return AgentConfig{}, err
				}
				if d == 0 {
					return AgentConfig{}, fmt.Errorf("line %d: \"rate_interval\" must be positive; omit it for the default (the rate limit cannot be disabled)", kNode.Line)
				}
				agent.RateInterval = d
			}
		case "memory":
			if s, ok, err := decodeOptionalString("memory", vNode); err != nil {
				return AgentConfig{}, err
			} else if ok {
				if err := mark("memory", kNode.Line); err != nil {
					return AgentConfig{}, err
				}
				agent.Memory = s
			}
		case "reply":
			if s, ok, err := decodeOptionalString("reply", vNode); err != nil {
				return AgentConfig{}, err
			} else if ok {
				if err := mark("reply", kNode.Line); err != nil {
					return AgentConfig{}, err
				}
				agent.Reply = s
			}
		case "delegate":
			if b, ok, err := decodeOptionalBool("delegate", vNode); err != nil {
				return AgentConfig{}, err
			} else if ok {
				if err := mark("delegate", kNode.Line); err != nil {
					return AgentConfig{}, err
				}
				agent.Delegate = &b
			}
		case "triggers":
			if isYAMLNull(vNode) {
				continue
			}
			if err := mark("triggers", kNode.Line); err != nil {
				return AgentConfig{}, err
			}
			triggers, err := parseAgentTriggersNode(name, vNode)
			if err != nil {
				return AgentConfig{}, err
			}
			agent.Triggers = triggers
		default:
			return AgentConfig{}, fmt.Errorf("line %d: unknown key %q in agent %q", kNode.Line, key, name)
		}
	}
	return agent, nil
}

func parseAgentTriggersNode(agentName string, v *yaml.Node) ([]AgentTriggerConfig, error) {
	if isYAMLNull(v) {
		return nil, nil
	}
	if v.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("line %d: \"triggers\" in agent %q must be a list", v.Line, agentName)
	}
	triggers := make([]AgentTriggerConfig, 0, len(v.Content))
	for _, rawElem := range v.Content {
		elem := unwrapAlias(rawElem)
		if isYAMLNull(elem) {
			return nil, fmt.Errorf("line %d: \"triggers\" in agent %q cannot contain null entries", elem.Line, agentName)
		}
		if elem.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("line %d: \"triggers\" entries in agent %q must be mappings", elem.Line, agentName)
		}
		trig, err := parseAgentTriggerNode(agentName, elem)
		if err != nil {
			return nil, err
		}
		triggers = append(triggers, trig)
	}
	return triggers, nil
}

func parseAgentTriggerNode(agentName string, m *yaml.Node) (AgentTriggerConfig, error) {
	var trig AgentTriggerConfig
	seen := make(map[string]int, len(m.Content)/2)
	for i := 0; i < len(m.Content); i += 2 {
		kNode, vNode := unwrapAlias(m.Content[i]), unwrapAlias(m.Content[i+1])
		if kNode.Kind != yaml.ScalarNode || kNode.Tag != "!!str" {
			return AgentTriggerConfig{}, fmt.Errorf("line %d: YAML key in trigger for agent %q must be a string", kNode.Line, agentName)
		}
		key := kNode.Value
		if prev, dup := seen[key]; dup {
			return AgentTriggerConfig{}, fmt.Errorf("line %d: duplicate key %q in trigger for agent %q (already seen on line %d)", kNode.Line, key, agentName, prev)
		}
		seen[key] = kNode.Line

		switch key {
		case "event":
			if s, ok, err := decodeOptionalString("event", vNode); err != nil {
				return AgentTriggerConfig{}, err
			} else if ok {
				trig.Event = s
			}
		case "match":
			if s, ok, err := decodeOptionalString("match", vNode); err != nil {
				return AgentTriggerConfig{}, err
			} else if ok {
				trig.Match = s
			}
		case "command":
			if s, ok, err := decodeOptionalString("command", vNode); err != nil {
				return AgentTriggerConfig{}, err
			} else if ok {
				trig.Command = s
			}
		case "addressed":
			if b, ok, err := decodeOptionalBool("addressed", vNode); err != nil {
				return AgentTriggerConfig{}, err
			} else if ok {
				trig.Addressed = &b
			}
		case "private":
			if b, ok, err := decodeOptionalBool("private", vNode); err != nil {
				return AgentTriggerConfig{}, err
			} else if ok {
				trig.Private = &b
			}
		case "channels":
			if items, ok, err := decodeOptionalStringSlice("channels", vNode); err != nil {
				return AgentTriggerConfig{}, err
			} else if ok {
				trig.Channels = items
			}
		case "from":
			if items, ok, err := decodeOptionalStringSlice("from", vNode); err != nil {
				return AgentTriggerConfig{}, err
			} else if ok {
				trig.From = items
			}
		case "mode":
			if s, ok, err := decodeOptionalString("mode", vNode); err != nil {
				return AgentTriggerConfig{}, err
			} else if ok {
				trig.Mode = s
			}
		case "target_self":
			if b, ok, err := decodeOptionalBool("target_self", vNode); err != nil {
				return AgentTriggerConfig{}, err
			} else if ok {
				trig.TargetSelf = b
			}
		case "fallthrough":
			if b, ok, err := decodeOptionalBool("fallthrough", vNode); err != nil {
				return AgentTriggerConfig{}, err
			} else if ok {
				trig.Fallthrough = b
			}
		default:
			return AgentTriggerConfig{}, fmt.Errorf("line %d: unknown key %q in trigger for agent %q", kNode.Line, key, agentName)
		}
	}
	return trig, nil
}

func decodeOptionalString(field string, v *yaml.Node) (string, bool, error) {
	if isYAMLNull(v) {
		return "", false, nil
	}
	if v.Kind != yaml.ScalarNode {
		return "", false, fmt.Errorf("line %d: %q must be a scalar string", v.Line, field)
	}
	var s string
	if err := v.Decode(&s); err != nil {
		return "", false, fmt.Errorf("line %d: invalid string for %q: %w", v.Line, field, err)
	}
	return s, true, nil
}

func decodeOptionalBool(field string, v *yaml.Node) (bool, bool, error) {
	if isYAMLNull(v) {
		return false, false, nil
	}
	if v.Kind != yaml.ScalarNode || v.Tag != "!!bool" {
		return false, false, fmt.Errorf("line %d: %q must be a boolean", v.Line, field)
	}
	var b bool
	if err := v.Decode(&b); err != nil {
		return false, false, fmt.Errorf("line %d: invalid boolean for %q: %w", v.Line, field, err)
	}
	return b, true, nil
}

func decodeOptionalInt(field string, v *yaml.Node) (int, bool, error) {
	if isYAMLNull(v) {
		return 0, false, nil
	}
	if v.Kind != yaml.ScalarNode || v.Tag != "!!int" {
		return 0, false, fmt.Errorf("line %d: %q must be an integer", v.Line, field)
	}
	var n int
	if err := v.Decode(&n); err != nil {
		return 0, false, fmt.Errorf("line %d: invalid integer for %q: %w", v.Line, field, err)
	}
	return n, true, nil
}

func decodeOptionalZeroInt(field string, v *yaml.Node) (int, bool, error) {
	if isYAMLNull(v) {
		return 0, false, nil
	}
	if v.Kind == yaml.ScalarNode && v.Tag == "!!str" {
		if strings.EqualFold(v.Value, "off") || strings.EqualFold(v.Value, "default") {
			return 0, true, nil
		}
	}
	return decodeOptionalInt(field, v)
}

func decodeOptionalFloat(field string, v *yaml.Node) (float64, bool, error) {
	if isYAMLNull(v) {
		return 0, false, nil
	}
	if v.Kind != yaml.ScalarNode || (v.Tag != "!!float" && v.Tag != "!!int") {
		return 0, false, fmt.Errorf("line %d: %q must be a number", v.Line, field)
	}
	var f float64
	if err := v.Decode(&f); err != nil {
		return 0, false, fmt.Errorf("line %d: invalid number for %q: %w", v.Line, field, err)
	}
	return f, true, nil
}

func decodeOptionalZeroFloat(field string, v *yaml.Node) (float64, bool, error) {
	if isYAMLNull(v) {
		return 0, false, nil
	}
	if v.Kind == yaml.ScalarNode && v.Tag == "!!str" {
		if strings.EqualFold(v.Value, "off") || strings.EqualFold(v.Value, "default") {
			return 0, true, nil
		}
	}
	return decodeOptionalFloat(field, v)
}

func decodeOptionalDuration(field string, v *yaml.Node) (time.Duration, bool, error) {
	if isYAMLNull(v) {
		return 0, false, nil
	}
	if v.Kind != yaml.ScalarNode {
		return 0, false, fmt.Errorf("line %d: %q must be a duration", v.Line, field)
	}
	if v.Tag == "!!int" && v.Value == "0" {
		return 0, true, nil
	}
	if v.Tag != "!!str" {
		return 0, false, fmt.Errorf("line %d: %q must be a duration string (e.g. 10m, 5s, 0s)", v.Line, field)
	}
	d, err := time.ParseDuration(v.Value)
	if err != nil {
		return 0, false, fmt.Errorf("line %d: invalid duration for %q: %w", v.Line, field, err)
	}
	return d, true, nil
}

func decodeOptionalStringSlice(field string, v *yaml.Node) ([]string, bool, error) {
	if isYAMLNull(v) {
		return nil, false, nil
	}
	switch v.Kind {
	case yaml.SequenceNode:
		items := make([]string, 0, len(v.Content))
		for _, rawElem := range v.Content {
			elem := unwrapAlias(rawElem)
			if isYAMLNull(elem) {
				return nil, false, fmt.Errorf("line %d: %q cannot contain null entries", elem.Line, field)
			}
			if elem.Kind != yaml.ScalarNode {
				return nil, false, fmt.Errorf("line %d: %q entries must be strings", elem.Line, field)
			}
			var s string
			if err := elem.Decode(&s); err != nil {
				return nil, false, fmt.Errorf("line %d: invalid entry in %q: %w", elem.Line, field, err)
			}
			items = append(items, s)
		}
		return items, true, nil
	case yaml.ScalarNode:
		var s string
		if err := v.Decode(&s); err != nil {
			return nil, false, fmt.Errorf("line %d: invalid value for %q: %w", v.Line, field, err)
		}
		return splitCommaScalar(s), true, nil
	default:
		return nil, false, fmt.Errorf("line %d: %q must be a list of strings", v.Line, field)
	}
}

func splitCommaScalar(s string) []string {
	parts := strings.Split(s, ",")
	items := make([]string, len(parts))
	for i, item := range parts {
		items[i] = strings.TrimSpace(item)
	}
	return items
}
