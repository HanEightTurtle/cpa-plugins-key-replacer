package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
)

const (
	protocolOpenAIChat      = "openai"
	protocolOpenAIResponses = "openai-response"
	protocolClaude          = "claude"
	protocolGemini          = "gemini"
	protocolInteractions    = "interactions"
	protocolDecisions       = "openai-decisions"
	protocolSpeech          = "openai-speech"

	metadataRequestPath = "request_path"
	metadataSource      = "source"
	nestedModelSource   = "plugin_host_model_callback"
)

type orderedRule struct {
	ID        string          `json:"id" yaml:"id"`
	Type      string          `json:"type" yaml:"type"`
	Enabled   *bool           `json:"enabled,omitempty" yaml:"enabled,omitempty"`
	Scope     ruleScopeConfig `json:"scope,omitempty" yaml:"scope,omitempty"`
	Target    string          `json:"target,omitempty" yaml:"target,omitempty"`
	Pattern   string          `json:"pattern,omitempty" yaml:"pattern,omitempty"`
	Text      string          `json:"text,omitempty" yaml:"text,omitempty"`
	Position  string          `json:"position,omitempty" yaml:"position,omitempty"`
	Separator *string         `json:"separator,omitempty" yaml:"separator,omitempty"`
}

type ruleScopeConfig struct {
	Models    []string `json:"models,omitempty" yaml:"models,omitempty"`
	Protocols []string `json:"protocols,omitempty" yaml:"protocols,omitempty"`
}

type compiledScope struct {
	models    []*regexp.Regexp
	protocols map[string]struct{}
}

type compiledStripRule struct {
	id      string
	scope   compiledScope
	target  string
	pattern *regexp.Regexp
}

type compiledInjectRule struct {
	id        string
	scope     compiledScope
	target    string
	text      string
	position  string
	separator string
}

func compileOrderedRules(rawRules []orderedRule) ([]compiledStripRule, []compiledInjectRule, error) {
	stripRules := make([]compiledStripRule, 0, len(rawRules))
	injectRules := make([]compiledInjectRule, 0, len(rawRules))
	seenIDs := make(map[string]struct{}, len(rawRules))

	for index, rawRule := range rawRules {
		if rawRule.Enabled != nil && !*rawRule.Enabled {
			continue
		}
		id := strings.TrimSpace(rawRule.ID)
		if id == "" {
			id = fmt.Sprintf("rule-%d", index+1)
		}
		if _, exists := seenIDs[id]; exists {
			return nil, nil, fmt.Errorf("duplicate rule id %q", id)
		}
		seenIDs[id] = struct{}{}

		scope, errScope := compileScope(rawRule.Scope)
		if errScope != nil {
			return nil, nil, fmt.Errorf("rules[%d] (%s): %w", index, id, errScope)
		}
		ruleType := strings.ToLower(strings.TrimSpace(rawRule.Type))
		switch ruleType {
		case "strip":
			if strings.TrimSpace(rawRule.Pattern) == "" {
				return nil, nil, fmt.Errorf("rules[%d] (%s): pattern must not be empty", index, id)
			}
			compiledPattern, errCompile := regexp.Compile(rawRule.Pattern)
			if errCompile != nil {
				return nil, nil, fmt.Errorf("rules[%d] (%s): invalid RE2 pattern: %w", index, id, errCompile)
			}
			target, errTarget := normalizeStripTarget(rawRule.Target)
			if errTarget != nil {
				return nil, nil, fmt.Errorf("rules[%d] (%s): %w", index, id, errTarget)
			}
			stripRules = append(stripRules, compiledStripRule{id: id, scope: scope, target: target, pattern: compiledPattern})
		case "inject":
			if rawRule.Text == "" {
				return nil, nil, fmt.Errorf("rules[%d] (%s): text must not be empty", index, id)
			}
			target, errTarget := normalizeInjectTarget(rawRule.Target)
			if errTarget != nil {
				return nil, nil, fmt.Errorf("rules[%d] (%s): %w", index, id, errTarget)
			}
			position := strings.ToLower(strings.TrimSpace(rawRule.Position))
			if position == "" {
				position = "append"
			}
			if position != "prepend" && position != "append" {
				return nil, nil, fmt.Errorf("rules[%d] (%s): position must be prepend or append", index, id)
			}
			separator := "\n\n"
			if rawRule.Separator != nil {
				separator = *rawRule.Separator
			}
			injectRules = append(injectRules, compiledInjectRule{
				id: id, scope: scope, target: target, text: rawRule.Text, position: position, separator: separator,
			})
		default:
			return nil, nil, fmt.Errorf("rules[%d] (%s): type must be strip or inject", index, id)
		}
	}
	return stripRules, injectRules, nil
}

func compileScope(raw ruleScopeConfig) (compiledScope, error) {
	scope := compiledScope{}
	for index, modelPattern := range raw.Models {
		modelPattern = strings.TrimSpace(modelPattern)
		if modelPattern == "" {
			return compiledScope{}, fmt.Errorf("scope.models[%d] must not be empty", index)
		}
		compiledPattern, errCompile := compileModelGlob(modelPattern)
		if errCompile != nil {
			return compiledScope{}, fmt.Errorf("invalid model wildcard %q: %w", modelPattern, errCompile)
		}
		scope.models = append(scope.models, compiledPattern)
	}
	if len(raw.Protocols) > 0 {
		scope.protocols = make(map[string]struct{}, len(raw.Protocols))
		for index, rawProtocol := range raw.Protocols {
			protocol, okProtocol := normalizeConfiguredProtocol(rawProtocol)
			if !okProtocol {
				return compiledScope{}, fmt.Errorf("scope.protocols[%d] has unsupported protocol %q", index, rawProtocol)
			}
			scope.protocols[protocol] = struct{}{}
		}
	}
	return scope, nil
}

func compileModelGlob(pattern string) (*regexp.Regexp, error) {
	var expression strings.Builder
	expression.WriteByte('^')
	for _, char := range pattern {
		switch char {
		case '*':
			expression.WriteString(".*")
		case '?':
			expression.WriteByte('.')
		default:
			expression.WriteString(regexp.QuoteMeta(string(char)))
		}
	}
	expression.WriteByte('$')
	return regexp.Compile(expression.String())
}

func normalizeConfiguredProtocol(raw string) (string, bool) {
	value := strings.ToLower(strings.TrimSpace(raw))
	value = strings.ReplaceAll(value, "_", "-")
	switch value {
	case "openai", "openai-chat", "openai-chat-completions", "chat-completions":
		return protocolOpenAIChat, true
	case "openai-response", "openai-responses", "responses":
		return protocolOpenAIResponses, true
	case protocolClaude:
		return protocolClaude, true
	case protocolGemini:
		return protocolGemini, true
	case protocolInteractions, protocolDecisions:
		return value, true
	default:
		return "", false
	}
}

func supportsProtocol(format string) bool {
	switch format {
	case protocolOpenAIChat, protocolOpenAIResponses, protocolClaude, protocolGemini, protocolInteractions, protocolDecisions, protocolSpeech:
		return true
	}
	return false
}

func normalizeStripTarget(raw string) (string, error) {
	target := strings.ToLower(strings.TrimSpace(raw))
	target = strings.ReplaceAll(target, "_", "-")
	if target == "" {
		target = "all"
	}
	switch target {
	case "all", "system", "user", "assistant":
		return target, nil
	default:
		return "", fmt.Errorf("strip target must be all, system, user, or assistant")
	}
}

func normalizeInjectTarget(raw string) (string, error) {
	target := strings.ToLower(strings.TrimSpace(raw))
	target = strings.ReplaceAll(target, "_", "-")
	if target == "" {
		target = "system"
	}
	switch target {
	case "system", "last-user":
		return target, nil
	default:
		return "", fmt.Errorf("inject target must be system or last-user")
	}
}

func (scope compiledScope) matches(protocol, model, requestedModel string) bool {
	if len(scope.protocols) > 0 {
		if _, exists := scope.protocols[protocol]; !exists {
			return false
		}
	}
	if len(scope.models) == 0 {
		return true
	}
	for _, modelPattern := range scope.models {
		if modelPattern.MatchString(requestedModel) || modelPattern.MatchString(model) {
			return true
		}
	}
	return false
}

// Strip text and tool results before injection. Call arguments receive literal
// mappings only. An untouched document keeps its wire bytes.
func rewriteRequest(root map[string]any, req requestFormat, cfg *compiledConfig, hits *requestHits) ([]byte, []compiledRule, error) {
	protocol := req.protocol
	changed := false
	if !supportsProtocol(protocol) {
		return nil, nil, nil
	}
	if !cfg.rewritesAnything() {
		// Nothing to rewrite: do not decode-reserialize a payload the plugin
		// would otherwise hand back byte for byte.
		return nil, nil, nil
	}
	if protocol == protocolInteractions {
		// Native Interactions and the OpenAI translators read the snake_case key.
		if alias, exists := root["systemInstruction"]; exists {
			if _, canonical := root["system_instruction"]; !canonical {
				root["system_instruction"] = alias
			}
			delete(root, "systemInstruction")
			changed = true
		}
	}
	if protocol != protocolSpeech {
		for _, rule := range cfg.stripRules {
			if !rule.scope.matches(protocol, req.model, req.requestedModel) {
				continue
			}
			strip := func(text string) string { return rule.pattern.ReplaceAllString(text, "") }
			changed = transformPayloadText(root, protocol, rule.target, strip) || changed
			changed = (toolFields{target: rule.target, text: strip}).history(root, protocol) || changed
		}
		for _, rule := range cfg.injectRules {
			if protocol == protocolOpenAIResponses && rule.target == "system" {
				// Steers only carry input. CPA inherits omitted append instructions
				// from the parent response after this hook has run.
				_, explicit := root["instructions"]
				if root["type"] == "response.steer" || root["type"] == "response.append" && !explicit {
					continue
				}
			}
			if rule.scope.matches(protocol, req.model, req.requestedModel) && injectPayloadText(root, protocol, rule.target, rule.position, rule.separator, rule.text) {
				changed = true
			}
		}
	}
	var matched []compiledRule
	if cfg.rules != nil {
		replace := func(field string) func(string) string {
			return func(text string) string {
				return cfg.rules.replace(text, func(rule compiledRule) {
					if hits != nil && hits.add(rule.request, field) {
						matched = append(matched, rule)
					}
				})
			}
		}
		if protocol == protocolSpeech {
			changed = transformStringField(root, "text", roleUser, "all", replace("text")) || changed
		} else {
			changed = transformPayloadText(root, protocol, "all", replace("text")) || changed
			changed = (toolFields{target: "all", text: replace("arguments"), result: replace("result"), calls: true}).history(root, protocol) || changed
		}
	}
	if !changed {
		return nil, nil, nil
	}
	body, err := marshalPayload(root)
	return body, matched, err
}

// rewritesAnything reports whether any stage of the pipeline could change a
// payload. With no rules and no mappings the plugin is a no-op.
func (cfg *compiledConfig) rewritesAnything() bool {
	return cfg != nil && (cfg.rules != nil || len(cfg.stripRules) != 0 || len(cfg.injectRules) != 0)
}

// marshalPayload re-encodes a payload without HTML escaping. json.Marshal
// escapes <, > and & inside plain strings, so a rewrite would also change
// unrelated prompt text and invalidate upstream prompt caches for free.
func marshalPayload(value any) ([]byte, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n")), nil
}

func decodeJSONObject(raw []byte) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var root map[string]any
	if errDecode := decoder.Decode(&root); errDecode != nil {
		return nil, fmt.Errorf("decode request payload: %w", errDecode)
	}
	if root == nil {
		return nil, fmt.Errorf("request payload must be a JSON object")
	}
	var trailing any
	if errTrailing := decoder.Decode(&trailing); errTrailing != io.EOF {
		if errTrailing == nil {
			return nil, fmt.Errorf("request payload contains multiple JSON values")
		}
		return nil, fmt.Errorf("decode trailing request payload: %w", errTrailing)
	}
	return root, nil
}

func shouldSkipRequest(metadata map[string]any) bool {
	if strings.EqualFold(metadataString(metadata, metadataSource), nestedModelSource) {
		return true
	}
	path := strings.ToLower(metadataString(metadata, metadataRequestPath))
	if queryIndex := strings.IndexByte(path, '?'); queryIndex >= 0 {
		path = path[:queryIndex]
	}
	path = strings.TrimSuffix(path, "/")
	return strings.HasSuffix(path, "/images/generations") ||
		strings.HasSuffix(path, "/images/edits")
}

func metadataString(metadata map[string]any, key string) string {
	if len(metadata) == 0 {
		return ""
	}
	value, exists := metadata[key]
	if !exists || value == nil {
		return ""
	}
	if text, okText := value.(string); okText {
		return strings.TrimSpace(text)
	}
	return strings.TrimSpace(fmt.Sprint(value))
}
