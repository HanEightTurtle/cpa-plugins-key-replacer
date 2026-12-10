package main

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

func TestProtocolPayloadsStripThenInject(t *testing.T) {
	separator := "|"
	setTestConfig(t, pluginConfig{
		Rules: []orderedRule{
			{
				ID:      "strip-secret",
				Type:    "strip",
				Pattern: `(?i)secret\s*`,
				Target:  "all",
				Scope: ruleScopeConfig{
					Models:    []string{"*-model"},
					Protocols: []string{"openai-chat", "openai-responses", "claude", "gemini", "interactions"},
				},
			},
			{
				ID:        "inject-system",
				Type:      "inject",
				Text:      "INJECTED",
				Target:    "system",
				Position:  "append",
				Separator: &separator,
				Scope: ruleScopeConfig{
					Models:    []string{"*-model"},
					Protocols: []string{"openai-chat", "openai-responses", "claude", "gemini", "interactions"},
				},
			},
		},
		mappings: []replacementRule{},
	})

	tests := []struct {
		name     string
		protocol string
		path     string
		body     string
	}{
		{
			name: "openai chat completions", protocol: protocolOpenAIChat, path: "/v1/chat/completions",
			body: `{"model":"demo-model","messages":[{"role":"system","content":"base SECRET "},{"role":"user","content":[{"type":"text","text":"secret hello"}]}]}`,
		},
		{
			name: "openai responses", protocol: protocolOpenAIResponses, path: "/v1/responses",
			body: `{"model":"demo-model","instructions":"base SECRET ","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"secret hello"}]}]}`,
		},
		{
			name: "claude", protocol: protocolClaude, path: "/v1/messages",
			body: `{"model":"demo-model","system":[{"type":"text","text":"base SECRET "}],"messages":[{"role":"user","content":[{"type":"text","text":"secret hello"}]}]}`,
		},
		{
			name: "gemini", protocol: protocolGemini, path: "/v1beta/models/demo-model:generateContent",
			body: `{"model":"demo-model","system_instruction":{"parts":[{"text":"base SECRET "}]},"contents":[{"role":"user","parts":[{"text":"secret hello"}]}]}`,
		},
		{
			name: "interactions", protocol: protocolInteractions, path: "/v1beta/interactions",
			body: `{"model":"demo-model","system_instruction":{"parts":[{"text":"base SECRET "}]},"input":[{"type":"user_input","content":[{"type":"text","text":"secret hello"}]}]}`,
		},
	}

	for index, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			response := callScopedRequest(t, requestForRules{
				ID:       "protocol-" + string(rune('a'+index)),
				Protocol: test.protocol,
				Model:    "demo-model",
				Path:     test.path,
				Body:     test.body,
			})
			if len(response.Body) == 0 {
				t.Fatal("expected rewritten body")
			}
			bodyText := string(response.Body)
			if strings.Contains(strings.ToLower(bodyText), "secret") {
				t.Fatalf("strip rule did not remove secret: %s", bodyText)
			}
			if count := strings.Count(bodyText, "INJECTED"); count != 1 {
				t.Fatalf("injection count = %d, want 1: %s", count, bodyText)
			}
			if !strings.Contains(bodyText, "hello") {
				t.Fatalf("user text was lost: %s", bodyText)
			}
			var decoded map[string]any
			if errUnmarshal := json.Unmarshal(response.Body, &decoded); errUnmarshal != nil {
				t.Fatalf("rewritten body is invalid JSON: %v", errUnmarshal)
			}
			if decoded["model"] != "demo-model" {
				t.Fatalf("non-text model field changed: %#v", decoded["model"])
			}
		})
	}
}

func TestAllStripRulesRunBeforeInjectionRules(t *testing.T) {
	separator := "|"
	setTestConfig(t, pluginConfig{
		Rules: []orderedRule{
			{ID: "inject-first-in-config", Type: "inject", Text: "REMOVE KEEP", Target: "system", Separator: &separator},
			{ID: "strip-second-in-config", Type: "strip", Pattern: "REMOVE", Target: "all"},
		},
		mappings: []replacementRule{},
	})

	response := callScopedRequest(t, requestForRules{
		ID: "strip-before-inject", Protocol: protocolOpenAIChat, Model: "gpt-5", Path: "/v1/chat/completions",
		Body: `{"messages":[{"role":"system","content":"base REMOVE"},{"role":"user","content":"hello"}]}`,
	})
	if got := string(response.Body); !strings.Contains(got, `base |REMOVE KEEP`) {
		t.Fatalf("strip/inject ordering is wrong: %s", got)
	}
}

func TestInjectionRulesPreserveRelativeOrder(t *testing.T) {
	separator := "|"
	setTestConfig(t, pluginConfig{
		Rules: []orderedRule{
			{ID: "first", Type: "inject", Text: "A", Separator: &separator},
			{ID: "second", Type: "inject", Text: "B", Separator: &separator},
		},
		mappings: []replacementRule{},
	})
	response := callScopedRequest(t, requestForRules{
		ID: "ordered-inject", Protocol: protocolOpenAIChat, Model: "gpt-5", Path: "/v1/chat/completions",
		Body: `{"messages":[{"role":"system","content":"base"},{"role":"user","content":"hello"}]}`,
	})
	if got := string(response.Body); !strings.Contains(got, `base|A|B`) {
		t.Fatalf("injection order is wrong: %s", got)
	}
}

func TestRuleScopeUsesModelWildcardsAndInboundProtocol(t *testing.T) {
	setTestConfig(t, pluginConfig{
		Rules: []orderedRule{{
			ID: "scoped", Type: "inject", Text: "SCOPED",
			Scope: ruleScopeConfig{Models: []string{"gpt-?"}, Protocols: []string{"openai-chat"}},
		}},
		mappings: []replacementRule{},
	})
	body := `{"messages":[{"role":"user","content":"hello"}]}`

	matched := callScopedRequest(t, requestForRules{ID: "scope-match", Protocol: protocolOpenAIChat, Model: "gpt-4", Path: "/v1/chat/completions", Body: body})
	if !strings.Contains(string(matched.Body), "SCOPED") {
		t.Fatalf("matching scope did not inject: %s", matched.Body)
	}
	unmatchedModel := callScopedRequest(t, requestForRules{ID: "scope-model-miss", Protocol: protocolOpenAIChat, Model: "gpt-40", Path: "/v1/chat/completions", Body: body})
	if len(unmatchedModel.Body) != 0 {
		t.Fatalf("model wildcard unexpectedly matched: %s", unmatchedModel.Body)
	}
	unmatchedProtocol := callScopedRequest(t, requestForRules{
		ID: "scope-protocol-miss", Protocol: protocolClaude, Model: "gpt-4", Path: "/v1/messages",
		Body: `{"messages":[{"role":"user","content":"hello"}]}`,
	})
	if len(unmatchedProtocol.Body) != 0 {
		t.Fatalf("protocol scope unexpectedly matched: %s", unmatchedProtocol.Body)
	}
}

func TestDuplicateRequestDoesNotInjectTwice(t *testing.T) {
	setTestConfig(t, pluginConfig{
		Rules:    []orderedRule{{ID: "once", Type: "inject", Text: "ONCE"}},
		mappings: []replacementRule{},
	})
	original := `{"messages":[{"role":"user","content":"hello"}]}`
	first := callScopedRequest(t, requestForRules{ID: "duplicate", Protocol: protocolOpenAIChat, Model: "gpt-5", Path: "/v1/chat/completions", Body: original})
	if count := strings.Count(string(first.Body), "ONCE"); count != 1 {
		t.Fatalf("first injection count = %d: %s", count, first.Body)
	}

	replayedOriginal := callScopedRequest(t, requestForRules{ID: "duplicate", Protocol: protocolOpenAIChat, Model: "gpt-5", Path: "/v1/chat/completions", Body: original})
	if string(replayedOriginal.Body) != string(first.Body) {
		t.Fatalf("original replay did not return cached transformed body\nfirst: %s\nreplay: %s", first.Body, replayedOriginal.Body)
	}
	alreadyTransformed := callScopedRequest(t, requestForRules{ID: "duplicate", Protocol: protocolOpenAIChat, Model: "gpt-5", Path: "/v1/chat/completions", Body: string(first.Body)})
	if len(alreadyTransformed.Body) != 0 {
		t.Fatalf("transformed replay was processed again: %s", alreadyTransformed.Body)
	}

	preexisting := callScopedRequest(t, requestForRules{
		ID: "preexisting", Protocol: protocolOpenAIChat, Model: "gpt-5", Path: "/v1/chat/completions",
		Body: `{"messages":[{"role":"system","content":"ONCE"},{"role":"user","content":"hello"}]}`,
	})
	if len(preexisting.Body) != 0 {
		t.Fatalf("existing injection was duplicated: %s", preexisting.Body)
	}
}

func TestSpecialRequestsAreSkipped(t *testing.T) {
	setTestConfig(t, pluginConfig{
		Rules:    []orderedRule{{ID: "inject", Type: "inject", Text: "SHOULD_NOT_APPEAR"}},
		mappings: []replacementRule{},
	})

	tests := []requestForRules{
		{ID: "image-generation", Protocol: protocolOpenAIChat, Model: "gpt-image-1", Path: "/v1/images/generations?quality=high", Body: `{"messages":[]}`},
		{ID: "image-edit", Protocol: protocolOpenAIChat, Model: "gpt-image-1", Path: "/v1/images/edits", Body: `{"messages":[]}`},
		{ID: "nested", Protocol: protocolOpenAIChat, Model: "gpt-5", Path: "", Body: `{"messages":[{"role":"user","content":"hello"}]}`, Metadata: map[string]any{metadataSource: nestedModelSource}},
	}
	for _, test := range tests {
		response := callScopedRequest(t, test)
		if len(response.Body) != 0 {
			t.Fatalf("%s was not skipped: %s", test.ID, response.Body)
		}
	}
	if count := activeRequestCount(); count != 0 {
		t.Fatalf("skipped requests created %d active states", count)
	}
}

func TestLastUserInjectionAcrossProtocols(t *testing.T) {
	setTestConfig(t, pluginConfig{
		Rules:    []orderedRule{{ID: "last-user", Type: "inject", Target: "last-user", Text: "TAIL"}},
		mappings: []replacementRule{},
	})
	tests := []requestForRules{
		{ID: "last-openai", Protocol: protocolOpenAIChat, Model: "m", Path: "/v1/chat/completions", Body: `{"messages":[{"role":"user","content":"hello"}]}`},
		{ID: "last-responses", Protocol: protocolOpenAIResponses, Model: "m", Path: "/v1/responses", Body: `{"input":"hello"}`},
		{ID: "last-claude", Protocol: protocolClaude, Model: "m", Path: "/v1/messages", Body: `{"messages":[{"role":"user","content":"hello"}]}`},
		{ID: "last-gemini", Protocol: protocolGemini, Model: "m", Path: "/v1beta/models/m:generateContent", Body: `{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`},
		{ID: "last-interactions", Protocol: protocolInteractions, Model: "m", Path: "/v1beta/interactions", Body: `{"input":[{"type":"user_input","text":"hello"}]}`},
	}
	for _, test := range tests {
		response := callScopedRequest(t, test)
		if count := strings.Count(string(response.Body), "TAIL"); count != 1 {
			t.Fatalf("%s injection count = %d: %s", test.ID, count, response.Body)
		}
	}
}

func TestGeminiRoleInferenceMatchesCPA(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "omitted roles alternate",
			body: `{"contents":[{"parts":[{"text":"USER:first"}]},{"parts":[{"text":"ASSISTANT:second"}]},{"parts":[{"text":"USER:third"}]},{"parts":[{"text":"ASSISTANT:last"}]}]}`,
			want: `{"contents":[{"parts":[{"text":"first"}]},{"parts":[{"text":"second"}]},{"parts":[{"text":"third"},{"text":"TAIL"}]},{"parts":[{"text":"last"}]}]}`,
		},
		{
			name: "function and tool aliases",
			body: `{"contents":[{"role":"function","parts":[{"text":"USER:result"},{"functionResponse":{"name":"f","response":{"text":"USER:keep"}}}]},{"role":"tool","parts":[{"text":"USER:next"}]},{"role":" MODEL ","parts":[{"text":"ASSISTANT:answer"}]}]}`,
			want: `{"contents":[{"role":"function","parts":[{"text":"result"},{"functionResponse":{"name":"f","response":{"text":"keep"}}}]},{"role":"tool","parts":[{"text":"next"},{"text":"TAIL"}]},{"role":" MODEL ","parts":[{"text":"answer"}]}]}`,
		},
		{
			name: "camel case function parts override alternation",
			body: `{"contents":[{"parts":[{"text":"ASSISTANT:call"},{"functionCall":{"name":"f","args":{"text":"ASSISTANT:keep"}}}]},{"parts":[{"text":"USER:result"},{"functionResponse":{"name":"f","response":{"text":"USER:keep"}}}]},{"parts":[{"text":"ASSISTANT:answer"}]}]}`,
			want: `{"contents":[{"parts":[{"text":"call"},{"functionCall":{"name":"f","args":{"text":"ASSISTANT:keep"}}}]},{"parts":[{"text":"result"},{"functionResponse":{"name":"f","response":{"text":"keep"}}},{"text":"TAIL"}]},{"parts":[{"text":"answer"}]}]}`,
		},
		{
			name: "snake case parts and unrecognized role",
			body: `{"contents":[{"role":"unknown","parts":[{"text":"ASSISTANT:call"},{"function_call":{"name":"f","args":{"text":"ASSISTANT:keep"}}}]},{"parts":[{"text":"USER:result"},{"function_response":{"name":"f","response":{"text":"USER:keep"}}}]},{"role":"unknown","parts":[{"text":"ASSISTANT:answer"}]}]}`,
			want: `{"contents":[{"role":"unknown","parts":[{"text":"call"},{"function_call":{"name":"f","args":{"text":"ASSISTANT:keep"}}}]},{"parts":[{"text":"result"},{"function_response":{"name":"f","response":{"text":"keep"}}},{"text":"TAIL"}]},{"role":"unknown","parts":[{"text":"answer"}]}]}`,
		},
		{
			name: "function response overrides alternating assistant",
			body: `{"contents":[{"role":"user","parts":[{"text":"USER:first"}]},{"parts":[{"text":"USER:result"},{"functionResponse":{"name":"f","response":{"text":"USER:keep"}}}]}]}`,
			want: `{"contents":[{"role":"user","parts":[{"text":"first"}]},{"parts":[{"text":"result"},{"functionResponse":{"name":"f","response":{"text":"keep"}}},{"text":"TAIL"}]}]}`,
		},
		{
			name: "null and scalar function fields do not select a role",
			body: `{"contents":[{"parts":[{"text":"USER:first","functionCall":null}]},{"parts":[{"text":"ASSISTANT:second","function_response":42}]}]}`,
			want: `{"contents":[{"parts":[{"text":"first","functionCall":null},{"text":"TAIL"}]},{"parts":[{"text":"second","function_response":42}]}]}`,
		},
		{
			name: "explicit role takes precedence over function parts",
			body: `{"contents":[{"role":"user","parts":[{"text":"USER:call"},{"functionCall":{"name":"f","args":{"text":"USER:keep"}}}]},{"role":"assistant","parts":[{"text":"ASSISTANT:result"},{"functionResponse":{"name":"f","response":{"text":"ASSISTANT:keep"}}}]}]}`,
			want: `{"contents":[{"role":"user","parts":[{"text":"call"},{"functionCall":{"name":"f","args":{"text":"USER:keep"}}},{"text":"TAIL"}]},{"role":"assistant","parts":[{"text":"result"},{"functionResponse":{"name":"f","response":{"text":"ASSISTANT:keep"}}}]}]}`,
		},
		{
			name: "assistant text does not suppress user injection",
			body: `{"contents":[{"parts":[{"text":"USER:first"}]},{"parts":[{"text":"ASSISTANT:TAIL"}]}]}`,
			want: `{"contents":[{"parts":[{"text":"first"},{"text":"TAIL"}]},{"parts":[{"text":"TAIL"}]}]}`,
		},
		{
			name: "no user turn appends one",
			body: `{"contents":[{"parts":[{"text":"ASSISTANT:call"},{"functionCall":{"name":"f","args":{"text":"ASSISTANT:keep"}}}]}]}`,
			want: `{"contents":[{"parts":[{"text":"call"},{"functionCall":{"name":"f","args":{"text":"ASSISTANT:keep"}}}]},{"role":"user","parts":[{"text":"TAIL"}]}]}`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			setTestConfig(t, pluginConfig{Rules: []orderedRule{
				{Type: "strip", Target: "user", Pattern: "USER:"},
				{Type: "strip", Target: "assistant", Pattern: "ASSISTANT:"},
				{Type: "inject", Target: "last-user", Text: "TAIL"},
			}})
			response := callScopedRequest(t, requestForRules{
				ID: "gemini-roles", Protocol: protocolGemini, Model: "gemini-model",
				Path: "/v1beta/models/gemini-model:generateContent", Body: test.body,
			})
			var got, want any
			if err := json.Unmarshal(response.Body, &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(test.want), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("Gemini payload = %s, want %s", response.Body, test.want)
			}
			replay := callScopedRequest(t, requestForRules{
				ID: "gemini-roles", Protocol: protocolGemini, Model: "gemini-model",
				Path: "/v1beta/models/gemini-model:generateContent", Body: string(response.Body),
			})
			if len(replay.Body) != 0 {
				t.Fatalf("replayed request was rewritten again: %s", replay.Body)
			}
		})
	}
}

func TestRulesHotReconfigureWithoutRestart(t *testing.T) {
	setTestConfig(t, pluginConfig{
		Rules:    []orderedRule{{ID: "old", Type: "inject", Text: "OLD"}},
		mappings: []replacementRule{},
	})
	body := `{"messages":[{"role":"user","content":"hello"}]}`
	oldResponse := callScopedRequest(t, requestForRules{ID: "hot-old", Protocol: protocolOpenAIChat, Model: "gpt-5", Path: "/v1/chat/completions", Body: body})
	if !strings.Contains(string(oldResponse.Body), "OLD") {
		t.Fatalf("old config was not applied: %s", oldResponse.Body)
	}

	configureForTest(t, pluginConfig{
		Rules:    []orderedRule{{ID: "new", Type: "inject", Text: "NEW"}},
		mappings: []replacementRule{},
	})
	newResponse := callScopedRequest(t, requestForRules{ID: "hot-new", Protocol: protocolOpenAIChat, Model: "gpt-5", Path: "/v1/chat/completions", Body: body})
	if !strings.Contains(string(newResponse.Body), "NEW") || strings.Contains(string(newResponse.Body), "OLD") {
		t.Fatalf("hot config was not applied: %s", newResponse.Body)
	}
	replayedOld := callScopedRequest(t, requestForRules{ID: "hot-old", Protocol: protocolOpenAIChat, Model: "gpt-5", Path: "/v1/chat/completions", Body: body})
	if string(replayedOld.Body) != string(oldResponse.Body) {
		t.Fatalf("in-flight request did not retain its processed body\nold: %s\nreplay: %s", oldResponse.Body, replayedOld.Body)
	}
}

func TestInvalidRE2PatternIsRejected(t *testing.T) {
	_, errCompile := compileConfig(pluginConfig{
		Rules:    []orderedRule{{ID: "bad", Type: "strip", Pattern: `secret(?=value)`}},
		mappings: []replacementRule{},
	})
	if errCompile == nil || !strings.Contains(errCompile.Error(), "invalid RE2 pattern") {
		t.Fatalf("compileConfig error = %v, want invalid RE2 pattern", errCompile)
	}
}

func TestStripPatternPreservesSignificantWhitespace(t *testing.T) {
	setTestConfig(t, pluginConfig{
		Rules:    []orderedRule{{ID: "spaced", Type: "strip", Pattern: ` secret `}},
		mappings: []replacementRule{},
	})
	response := callScopedRequest(t, requestForRules{
		ID: "spaced-pattern", Protocol: protocolOpenAIChat, Model: "gpt-5", Path: "/v1/chat/completions",
		Body: `{"messages":[{"role":"user","content":"keep secret suffixsecretkeep"}]}`,
	})
	if got := string(response.Body); !strings.Contains(got, `keepsuffixsecretkeep`) {
		t.Fatalf("strip pattern whitespace was not preserved: %s", got)
	}
}

func TestExampleConfigIsValid(t *testing.T) {
	raw, errRead := os.ReadFile("config.example.yaml")
	if errRead != nil {
		t.Fatal(errRead)
	}
	var document struct {
		Plugins struct {
			Configs map[string]yaml.Node `yaml:"configs"`
		} `yaml:"plugins"`
	}
	if errUnmarshal := yaml.Unmarshal(raw, &document); errUnmarshal != nil {
		t.Fatalf("parse config.example.yaml: %v", errUnmarshal)
	}
	configNode, exists := document.Plugins.Configs[pluginID]
	if !exists {
		t.Fatalf("config.example.yaml does not contain %q", pluginID)
	}
	cfg := defaultPluginConfig()
	if errDecode := configNode.Decode(&cfg); errDecode != nil {
		t.Fatalf("decode %q config: %v", pluginID, errDecode)
	}
	cfg.mappings, errRead = loadReplacementMappings("keyword-replacer")
	if errRead != nil || len(cfg.mappings) == 0 {
		t.Fatalf("load example mappings: %v, %v", cfg.mappings, errRead)
	}
	if _, errCompile := compileConfig(cfg); errCompile != nil {
		t.Fatalf("compile config.example.yaml: %v", errCompile)
	}
}

type requestForRules struct {
	ID       string
	Protocol string
	Model    string
	Path     string
	Body     string
	Metadata map[string]any
}

func callScopedRequest(t *testing.T, input requestForRules) pluginapi.RequestInterceptResponse {
	t.Helper()
	metadata := make(map[string]any, len(input.Metadata)+1)
	for key, value := range input.Metadata {
		metadata[key] = value
	}
	if input.Path != "" {
		metadata[metadataRequestPath] = input.Path
	}
	raw, errMarshal := json.Marshal(pluginapi.RequestInterceptRequest{
		RequestID:      input.ID,
		SourceFormat:   input.Protocol,
		Model:          input.Model,
		RequestedModel: input.Model,
		Body:           []byte(input.Body),
		Metadata:       metadata,
	})
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	responseRaw, errHandle := handleMethod("request.intercept_before", raw)
	if errHandle != nil {
		t.Fatal(errHandle)
	}
	return decodeEnvelopeResult[pluginapi.RequestInterceptResponse](t, responseRaw)
}

func TestLastUserDedupOnlyChecksSelectedTurn(t *testing.T) {
	setTestConfig(t, pluginConfig{Rules: []orderedRule{{Type: "inject", Target: "last-user", Text: "TAIL"}}})
	for _, tc := range []struct{ protocol, body string }{
		{"openai", `{"messages":[{"role":"user","content":"old TAIL"},{"role":"user","content":[{"type":"text","text":"new"}]}]}`},
		{"claude", `{"messages":[{"role":"user","content":"old TAIL"},{"role":"user","content":"new"}]}`},
		{"gemini", `{"contents":[{"parts":[{"text":"old TAIL"}]},{"role":"model","parts":[{"text":"ok"}]},{"parts":[{"text":"new"}]}]}`},
		{"openai-response", `{"input":[{"type":"message","role":"user","content":"old TAIL"},{"type":"message","role":"user","content":[{"type":"input_text","text":"new"}]}]}`},
		{"interactions", `{"input":{"steps":[{"type":"user_input","text":"old TAIL"},{"type":"user_input","content":[{"type":"text","text":"new"}]}]}}`},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			req := requestForRules{ID: tc.protocol, Protocol: tc.protocol, Body: tc.body}
			first := callScopedRequest(t, req)
			if strings.Count(string(first.Body), "TAIL") != 2 {
				t.Fatalf("historical turn suppressed injection: %s", first.Body)
			}
			req.ID += "-new"
			req.Body = string(first.Body)
			if got := callScopedRequest(t, req); got.Body != nil {
				t.Fatalf("selected turn received duplicate: %s", got.Body)
			}
		})
	}
}

func TestInteractionsSystemInstructionUsesCanonicalString(t *testing.T) {
	separator := "|"
	setTestConfig(t, pluginConfig{Rules: []orderedRule{
		{Type: "strip", Target: "system", Pattern: "DROP "},
		{Type: "inject", Target: "system", Text: "policy", Separator: &separator},
	}, mappings: []replacementRule{{"private", "public"}}})

	for _, tc := range []struct {
		name, protocol, input, want string
	}{
		{"absent", protocolInteractions, `{"input":"hello"}`, `{"input":"hello","system_instruction":"policy"}`},
		{"canonical", protocolInteractions, `{"input":"hello","system_instruction":"DROP private","systemInstruction":"policy"}`, `{"input":"hello","system_instruction":"public|policy"}`},
		{"deduplicate", protocolInteractions, `{"input":"hello","system_instruction":"DROP private|policy","systemInstruction":"ignored"}`, `{"input":"hello","system_instruction":"public|policy"}`},
		{"noncanonical dedup", protocolInteractions, `{"input":"hello","instructions":"policy"}`, `{"input":"hello","instructions":"policy","system_instruction":"policy"}`},
		{"alias", protocolInteractions, `{"input":"hello","systemInstruction":"DROP private"}`, `{"input":"hello","system_instruction":"public|policy"}`},
		{"gemini", protocolGemini, `{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`, `{"contents":[{"role":"user","parts":[{"text":"hello"}]}],"system_instruction":{"parts":[{"text":"policy"}]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := callScopedRequest(t, requestForRules{ID: t.Name(), Protocol: tc.protocol, Body: tc.input})
			requireJSONEqual(t, got.Body, tc.want)
		})
	}
}
