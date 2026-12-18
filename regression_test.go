package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"gopkg.in/yaml.v3"
)

func configureExpectError(t *testing.T, cfg pluginConfig) error {
	t.Helper()
	configYAML, errMarshal := yaml.Marshal(cfg)
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	raw, errMarshal := json.Marshal(lifecycleRequest{ConfigYAML: configYAML, SchemaVersion: pluginabi.SchemaVersion})
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	_, errConfigure := handleMethod(pluginabi.MethodPluginReconfigure, raw)
	return errConfigure
}

func collectStream(t *testing.T, id, protocol string, chunks []string) string {
	t.Helper()
	var out strings.Builder
	for index, chunk := range chunks {
		response := responseChunk(t, id, protocol, index, chunk)
		if response.DropChunk {
			continue
		}
		if response.Body != nil {
			out.Write(response.Body)
		} else {
			out.WriteString(chunk)
		}
	}
	return out.String()
}

// A truncated journal must not disable the mapping directory: the plugin keeps
// running old mappings while every management call fails, which hides the state.
func TestCorruptJournalIsQuarantinedAndStrandedFileSalvaged(t *testing.T) {
	setTestConfig(t, defaultPluginConfig())
	dir := t.TempDir()
	writeMappingTestFile(t, dir, "A.json", `{"alpha":"beta"}`)
	stage := filepath.Join(dir, mappingStagePrefix+"stranded")
	if err := os.Mkdir(stage, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "mapping"), []byte(`{"gamma":"delta"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, mappingPendingFilename), []byte("{truncated"), 0o600); err != nil {
		t.Fatal(err)
	}

	configureForTest(t, pluginConfig{ConfigPath: dir})

	if _, err := os.Stat(filepath.Join(dir, mappingPendingFilename)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal was not quarantined: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, mappingPendingFilename+mappingRejectedSuffix)); err != nil {
		t.Fatalf("rejected journal missing: %v", err)
	}
	request := callRequestInterceptor(t, "journal", `{"input":"alpha gamma"}`)
	requireJSONEqual(t, request.Body, `{"input":"beta delta"}`)
}

// A bare [DONE] used to release the original frames and drop the restored ones.
func TestBareDoneReleasesRestoredFrames(t *testing.T) {
	const id = "done-restored"
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"private", "public"}}})
	callScopedRequest(t, requestForRules{ID: id, Protocol: protocolOpenAIResponses, Model: "gpt-test", Body: `{"input":"private"}`})
	got := collectStream(t, id, protocolOpenAIResponses, []string{
		`event: response.created` + "\n" + `data: {"type":"response.created","response":{"id":"r1"}}`,
		`event: response.function_call_arguments.delta` + "\n" +
			`data: {"type":"response.function_call_arguments.delta","item_id":"i1","output_index":0,"delta":"{"}`,
		`event: response.output_text.delta` + "\n" + `data: {"type":"response.output_text.delta","delta":"public"}`,
		`[DONE]`,
	})
	if !strings.Contains(got, `"delta":"private"`) {
		t.Fatalf("restored text was dropped on [DONE]: %q", got)
	}
	if strings.Contains(got, `"delta":"public"`) {
		t.Fatalf("alias leaked on [DONE]: %q", got)
	}
	if strings.Contains(got, "}[DONE]") {
		t.Fatalf("[DONE] was concatenated onto the previous line: %q", got)
	}
}

// An abandoned Gemini partialArgs used to withhold every later frame.
func TestGeminiAbandonedPartialArgsReleasesStream(t *testing.T) {
	const id = "gemini-abandoned"
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"private", "public"}}})
	callScopedRequest(t, requestForRules{ID: id, Protocol: protocolGemini, Model: "gemini-test", Body: `{"contents":[{"role":"user","parts":[{"text":"private"}]}]}`})
	opening := `data: {"candidates":[{"index":0,"content":{"parts":[{"functionCall":{"name":"lookup","partialArgs":[{"jsonPath":"$.q","stringValue":"public"}],"willContinue":true}}]}}]}`
	// The frame that opens the call is legitimately held back for rewriting.
	responseChunk(t, id, protocolGemini, 0, opening)
	follow := `data: {"candidates":[{"index":0,"content":{"parts":[{"text":"public"}]}}]}`
	response := responseChunk(t, id, protocolGemini, 1, follow)
	if response.DropChunk {
		t.Fatal("stream stayed withheld after the call was abandoned")
	}
	body := follow
	if response.Body != nil {
		body = string(response.Body)
	}
	if !strings.Contains(body, `"text":"private"`) {
		t.Fatalf("text after the abandoned call was not restored: %q", body)
	}
}

func TestUnparsableRequestBodyPassesThrough(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"private", "public"}}})
	response := callRequestInterceptor(t, "bad-body", `{"input":`)
	if response.Terminate || response.Body != nil || response.StatusCode != 0 {
		t.Fatalf("unparsable body should pass through untouched: %+v", response)
	}
}

func TestMappingDirectoryRejectsTooManyFiles(t *testing.T) {
	setTestConfig(t, defaultPluginConfig())
	dir := t.TempDir()
	for index := 0; index <= maxMappingFiles; index++ {
		writeMappingTestFile(t, dir, fmt.Sprintf("file-%03d.json", index), `{"a":"b"}`)
	}
	err := configureExpectError(t, pluginConfig{ConfigPath: dir})
	if err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("expected a file-count limit error, got %v", err)
	}
}

func TestMappingDirectoryRejectsOversizedTotal(t *testing.T) {
	setTestConfig(t, defaultPluginConfig())
	dir := t.TempDir()
	file, errCreate := os.Create(filepath.Join(dir, "huge.json"))
	if errCreate != nil {
		t.Fatal(errCreate)
	}
	if err := file.Truncate(int64(maxTotalMappingBytes) + 1); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	err := configureExpectError(t, pluginConfig{ConfigPath: dir})
	if err == nil || !strings.Contains(err.Error(), "bytes of mappings") {
		t.Fatalf("expected a total-size limit error, got %v", err)
	}
}

func TestMergeRejectsTooManyMappings(t *testing.T) {
	rules := make([]replacementRule, maxMappings+1)
	for index := range rules {
		rules[index] = replacementRule{Request: fmt.Sprintf("k%d", index), Upstream: fmt.Sprintf("v%d", index)}
	}
	_, err := mergeMappingFiles(t.TempDir(), []string{"many.json"}, func(string) ([]replacementRule, error) {
		return rules, nil
	})
	if err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("expected a mapping-count limit error, got %v", err)
	}
}

func TestMappingFilenameRejectsOverlongName(t *testing.T) {
	if validMappingFilename(strings.Repeat("a", 251) + ".json") {
		t.Fatal("a name longer than 255 bytes must be rejected")
	}
	if !validMappingFilename(strings.Repeat("a", 250) + ".json") {
		t.Fatal("a 255 byte name must stay valid")
	}
}

// CPA v8.1.29 and newer reject any registration whose metadata omits name, version,
// author or repository, so these fields are part of the ABI contract.
func TestRegistrationMetadataSatisfiesHostValidation(t *testing.T) {
	registration := pluginRegistration()
	if registration.Metadata.Name == "" || registration.Metadata.Version == "" ||
		registration.Metadata.Author == "" || registration.Metadata.GitHubRepository == "" {
		t.Fatalf("incomplete metadata: %+v", registration.Metadata)
	}
	if registration.Metadata.Author == "custom" {
		t.Fatalf("author = %q, want a real value", registration.Metadata.Author)
	}
	capabilities := registration.Capabilities
	if !capabilities.RequestInterceptor || !capabilities.ResponseInterceptor || !capabilities.ManagementAPI {
		t.Fatalf("registration advertises no usable capability: %+v", capabilities)
	}
}

func TestArgumentBudgetIsReleasedAndCapsChannels(t *testing.T) {
	budget := &argumentBudget{}
	streams := argumentStreams{}
	key := deltaChannel{index: 0, field: "function_call"}
	current := streams.channel(key, budget)
	if current == nil {
		t.Fatal("a fresh budget should admit a channel")
	}
	current.data = []byte("12345")
	streams.add(current, 5)
	if budget.used != 5 {
		t.Fatalf("budget used = %d, want 5", budget.used)
	}
	streams.reset()
	if budget.used != 0 || streams.bytes != 0 || len(streams.open) != 0 {
		t.Fatalf("reset did not release the budget: %+v", budget)
	}
	budget.used = maxRequestArgumentBytes
	if streams.channel(deltaChannel{index: 1}, budget) != nil {
		t.Fatal("a spent budget must not admit new channels")
	}
	if !streams.exhausted {
		t.Fatal("spending the budget should exhaust the streams")
	}
}

func TestDocumentedRulesCompile(t *testing.T) {
	const rules = `
rules:
  - id: remove-sensitive-markers
    type: strip
    scope:
      models: ["gpt-*", "claude-*", "gemini-*"]
    target: all
    pattern: "(?is)<private>.*?</private>"
  - id: inject-policy
    type: inject
    scope:
      models: ["*"]
      protocols: ["openai-chat", "openai-responses", "claude", "gemini", "interactions"]
    target: system
    text: "Follow the organization policy."
    position: append
`
	var cfg pluginConfig
	if err := yaml.Unmarshal([]byte(rules), &cfg); err != nil {
		t.Fatal(err)
	}
	compiled, err := compileConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(compiled.stripRules) != 1 || len(compiled.injectRules) != 1 {
		t.Fatalf("documented rules compiled to %+v/%+v", compiled.stripRules, compiled.injectRules)
	}
}

func TestMappingCreateRespectsDirectoryLimits(t *testing.T) {
	setTestConfig(t, defaultPluginConfig())
	t.Run("file count", func(t *testing.T) {
		dir := t.TempDir()
		for index := 0; index < maxMappingFiles; index++ {
			writeMappingTestFile(t, dir, fmt.Sprintf("file-%03d.json", index), `{"k":"v"}`)
		}
		configureForTest(t, pluginConfig{ConfigPath: dir})
		content := `{"extra":"value"}`
		response := postMappingChange(t, mappingChange{
			Action: "create", File: "extra.json", Content: &content, Revision: getMapping(t, "").Revision,
		})
		requireMappingError(t, response, 409, "too_many_files")
	})
	t.Run("total bytes", func(t *testing.T) {
		dir := t.TempDir()
		value := strings.Repeat("a", (4<<20)-8)
		for index := 0; index < 8; index++ {
			writeMappingTestFile(t, dir, fmt.Sprintf("big-%d.json", index), `{"k":"`+value+`"}`)
		}
		configureForTest(t, pluginConfig{ConfigPath: dir})
		content := `{"extra":"value"}`
		response := postMappingChange(t, mappingChange{
			Action: "create", File: "extra.json", Content: &content, Revision: getMapping(t, "").Revision,
		})
		requireMappingError(t, response, 413, "config_too_large")
	})
}

// CPA v8.1.29 and newer treat /responses/compact as a first-class Responses turn. It
// carries the same input/instructions payload as a normal response, so masking
// must run before the compaction summary is generated.
func TestResponsesCompactUsesTheNormalRewritePipeline(t *testing.T) {
	setTestConfig(t, pluginConfig{
		Rules:    []orderedRule{{Type: "inject", Target: "system", Text: "POLICY"}},
		mappings: []replacementRule{{"testin", "testout"}},
	})
	const id = "responses-compact"
	out := callScopedRequest(t, requestForRules{
		ID: id, Protocol: protocolOpenAIResponses, Path: "/v1/responses/compact?trace=1",
		Body: `{"model":"gpt-5","instructions":"base","input":"testin"}`,
	})
	requireJSONEqual(t, out.Body, `{"model":"gpt-5","instructions":"base\n\nPOLICY","input":"testout"}`)
	complete(t, id)

	// Binary image endpoints still bypass the text pipeline.
	if got := callScopedRequest(t, requestForRules{
		ID: "images", Protocol: protocolOpenAIChat, Path: "/v1/images/generations",
		Body: `{"prompt":"testin"}`,
	}); got.Body != nil {
		t.Fatalf("image request was rewritten: %s", got.Body)
	}
}

func TestEmptyConfigurationIsANoOp(t *testing.T) {
	setTestConfig(t, pluginConfig{})
	request := callRequestInterceptor(t, "noop", `{"input":"private","instructions":"keep"}`)
	if request.Terminate || request.Body != nil {
		t.Fatalf("an empty configuration must not rewrite requests: %+v", request)
	}
	if response := callResponseInterceptor(t, "noop", `{"output_text":"public"}`); response.Body != nil {
		t.Fatalf("an empty configuration must not rewrite responses: %s", response.Body)
	}
}
