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
	opWatcher          *bool
	tools              []string
	toolsSet           bool
	showThinkingAction *bool
	showToolActions    *bool
	urlWatcher         *bool
	urlWatcherSilent   *bool
	sandbox            *bool
	subagents          *bool
	subagentModel      *string
	subagentTimeout    *time.Duration
	subagentMax        *int
	subagentMaxPerChat *int

	// Model
	model          *string
	maxTokens      *int
	temperature    *float64
	topP           *float64
	thinkingEffort *string
	stream         *bool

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
			}
		}

		// Handle null or non-mapping values for section-only keys.
		switch key {
		case "bot", "session", "api":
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
	case "opwatcher":
		return y.setBool("opwatcher", &y.opWatcher, v)
	case "tool", "tools":
		return y.setStringSlice("tool", &y.tools, &y.toolsSet, v)
	case "showthinkingaction":
		return y.setBool("showthinkingaction", &y.showThinkingAction, v)
	case "showtoolactions":
		return y.setBool("showtoolactions", &y.showToolActions, v)
	case "urlwatcher":
		return y.setBool("urlwatcher", &y.urlWatcher, v)
	case "urlwatchersilent":
		return y.setBool("urlwatchersilent", &y.urlWatcherSilent, v)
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
		return y.setInt("maxtokens", &y.maxTokens, v)
	case "temperature":
		return y.setFloat("temperature", &y.temperature, v)
	case "top_p":
		return y.setFloat("top_p", &y.topP, v)
	case "thinkingeffort":
		return y.setString("thinkingeffort", &y.thinkingEffort, v)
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
		return y.setDuration("sessionduration", &y.sessionDuration, v)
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
	case "opwatcher":
		return y.setBool("opwatcher", &y.opWatcher, v)
	case "tool", "tools":
		return y.setStringSlice("tool", &y.tools, &y.toolsSet, v)
	case "showthinkingaction":
		return y.setBool("showthinkingaction", &y.showThinkingAction, v)
	case "showtoolactions":
		return y.setBool("showtoolactions", &y.showToolActions, v)
	case "urlwatcher":
		return y.setBool("urlwatcher", &y.urlWatcher, v)
	case "urlwatchersilent":
		return y.setBool("urlwatchersilent", &y.urlWatcherSilent, v)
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
		return y.setInt("maxtokens", &y.maxTokens, v)
	case "temperature":
		return y.setFloat("temperature", &y.temperature, v)
	case "top_p":
		return y.setFloat("top_p", &y.topP, v)
	case "thinkingeffort":
		return y.setString("thinkingeffort", &y.thinkingEffort, v)
	case "stream":
		return y.setBool("stream", &y.stream, v)

	// Session
	case "chunkmax":
		return y.setInt("chunkmax", &y.chunkMax, v)
	case "maxcontext":
		return y.setInt("maxcontext", &y.maxContext, v)
	case "sessionduration":
		return y.setDuration("sessionduration", &y.sessionDuration, v)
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
		*dst = []string{s}
		*set = true
		return nil
	default:
		return fmt.Errorf("line %d: %q must be a list of strings", v.Line, canonical)
	}
}
