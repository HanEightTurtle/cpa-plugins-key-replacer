package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

func TestRequestResponseRoundTripUsesOnlyMatchedRules(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{
		{Request: "testin", Upstream: "testout"},
		{Request: "secret", Upstream: "public"},
	}})

	request := callRequestInterceptor(t, "request-1", `{"input":"testin only"}`)
	if got, want := string(request.Body), `{"input":"testout only"}`; got != want {
		t.Fatalf("request body = %q, want %q", got, want)
	}
	assertClearsBodyHeaders(t, request.ClearHeaders)

	response := callResponseInterceptor(t, "request-1", `{"output_text":"testout public"}`)
	if got, want := string(response.Body), `{"output_text":"testin public"}`; got != want {
		t.Fatalf("response body = %q, want %q", got, want)
	}
	assertClearsBodyHeaders(t, response.ClearHeaders)

	complete(t, "request-1")
	if count := activeRequestCount(); count != 0 {
		t.Fatalf("active request count = %d, want 0", count)
	}
}

func TestNoRequestMatchLeavesResponseUnchanged(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"testin", "testout"}}})

	request := callRequestInterceptor(t, "request-2", `{"input":"hello"}`)
	if len(request.Body) != 0 {
		t.Fatalf("unexpected request rewrite: %q", request.Body)
	}
	response := callResponseInterceptor(t, "request-2", `{"output_text":"testout"}`)
	if len(response.Body) != 0 {
		t.Fatalf("unexpected response rewrite: %q", response.Body)
	}
}

func TestAfterAuthDoesNotApplyRulesTwice(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{
		{Request: "A", Upstream: "B"},
		{Request: "B", Upstream: "C"},
	}})

	before := callRequestInterceptor(t, "request-3", `{"input":"A"}`)
	if got, want := string(before.Body), `{"input":"B"}`; got != want {
		t.Fatalf("before-auth body = %q, want %q", got, want)
	}

	for _, tc := range []struct {
		name string
		body []byte
	}{
		{name: "legacy-body", body: before.Body},
		{name: "omitted-body"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, errMarshal := json.Marshal(pluginapi.RequestInterceptRequest{RequestID: "request-3", Body: tc.body})
			if errMarshal != nil {
				t.Fatal(errMarshal)
			}
			afterRaw, errHandle := handleMethod(pluginabi.MethodRequestInterceptAfter, raw)
			if errHandle != nil {
				t.Fatal(errHandle)
			}
			after := decodeEnvelopeResult[pluginapi.RequestInterceptResponse](t, afterRaw)
			if len(after.Body) != 0 || len(after.BodyEdits) != 0 || len(after.Edits) != 0 || after.Terminate {
				t.Fatalf("after-auth unexpectedly modified the request: %+v", after)
			}
		})
	}

	response := callResponseInterceptor(t, "request-3", `{"output_text":"B"}`)
	if got, want := string(response.Body), `{"output_text":"A"}`; got != want {
		t.Fatalf("response body = %q, want %q", got, want)
	}
}

func TestLongerOverlappingKeywordWins(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{
		{Request: "test", Upstream: "short"},
		{Request: "testin", Upstream: "long"},
	}})

	request := callRequestInterceptor(t, "request-4", `{"input":"testin"}`)
	if got, want := string(request.Body), `{"input":"long"}`; got != want {
		t.Fatalf("request body = %q, want %q", got, want)
	}
	response := callResponseInterceptor(t, "request-4", `{"output_text":"long short"}`)
	if got, want := string(response.Body), `{"output_text":"testin short"}`; got != want {
		t.Fatalf("response body = %q, want %q", got, want)
	}
}

func TestStreamChunkRestoreAndCompletion(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"testin", "testout"}}})
	_ = callRequestInterceptor(t, "request-stream", `{"input":"testin"}`)

	for _, chunkIndex := range []int{pluginapi.StreamChunkHeaderInitIndex, 0, 1} {
		body, want := "", ""
		if chunkIndex >= 0 {
			body = "data: {\"delta\":\"testout\",\"type\":\"response.output_text.delta\"}\n\n"
			want = "data: {\"delta\":\"testin\",\"type\":\"response.output_text.delta\"}\n\n"
		}
		// The hooks must not depend on OriginalRequest or RequestBody: schema 13
		// lets the host omit them from response and stream header-init calls.
		raw, errMarshal := json.Marshal(map[string]any{
			"RequestID": "request-stream", "SourceFormat": protocolOpenAIResponses,
			"Body":       []byte(body),
			"ChunkIndex": chunkIndex,
		})
		if errMarshal != nil {
			t.Fatal(errMarshal)
		}
		responseRaw, errHandle := handleMethod(pluginabi.MethodResponseInterceptStreamChunk, raw)
		if errHandle != nil {
			t.Fatal(errHandle)
		}
		response := decodeEnvelopeResult[pluginapi.StreamChunkInterceptResponse](t, responseRaw)
		if got := string(response.Body); got != want {
			t.Fatalf("chunk %d body = %q, want %q", chunkIndex, got, want)
		}
	}

	complete(t, "request-stream")
	if count := activeRequestCount(); count != 0 {
		t.Fatalf("active request count = %d, want 0", count)
	}
}

func TestReconfigureKeepsInflightRestorePlan(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"testin", "testout"}}})
	_ = callRequestInterceptor(t, "old-request", `{"input":"testin"}`)

	configureForTest(t, pluginConfig{mappings: []replacementRule{{"newin", "newout"}}})
	oldResponse := callResponseInterceptor(t, "old-request", `{"output_text":"testout"}`)
	if got, want := string(oldResponse.Body), `{"output_text":"testin"}`; got != want {
		t.Fatalf("old response body = %q, want %q", got, want)
	}

	newRequest := callRequestInterceptor(t, "new-request", `{"input":"newin"}`)
	if got, want := string(newRequest.Body), `{"input":"newout"}`; got != want {
		t.Fatalf("new request body = %q, want %q", got, want)
	}
}

func TestRegistrationDeclaresAllRequiredCapabilities(t *testing.T) {
	setTestConfig(t, defaultPluginConfig())
	request, errMarshal := json.Marshal(lifecycleRequest{SchemaVersion: pluginabi.SchemaVersion})
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	raw, errHandle := handleMethod(pluginabi.MethodPluginRegister, request)
	if errHandle != nil {
		t.Fatal(errHandle)
	}
	got := decodeEnvelopeResult[registration](t, raw)
	if got.SchemaVersion != pluginabi.SchemaVersion {
		t.Fatalf("schema version = %d, want %d", got.SchemaVersion, pluginabi.SchemaVersion)
	}
	if got.Metadata.GitHubRepository != pluginRepository {
		t.Fatalf("GitHub repository = %q, want %q", got.Metadata.GitHubRepository, pluginRepository)
	}
	if len(got.Metadata.ConfigFields) != 1 {
		t.Fatalf("config fields = %+v, want only config_path", got.Metadata.ConfigFields)
	}
	configPathField := got.Metadata.ConfigFields[0]
	if configPathField.Name != "config_path" || configPathField.Type != pluginapi.ConfigFieldTypeString || configPathField.Default != defaultMappingDirectory {
		t.Fatalf("config field = %+v, want config_path string field defaulting to %q", configPathField, defaultMappingDirectory)
	}
	if !got.Capabilities.RequestInterceptor || !got.Capabilities.RequestLifecyclePlugin ||
		!got.Capabilities.ResponseInterceptor || !got.Capabilities.StreamChunkInterceptor ||
		!got.Capabilities.ManagementAPI {
		t.Fatalf("missing capability: %+v", got.Capabilities)
	}
	if !got.Capabilities.ResponseInterceptorOmitRequestBodies ||
		!got.Capabilities.StreamChunkOmitRequestBodiesOnHeaderInit {
		t.Fatalf("missing schema-13 request-body omission: %+v", got.Capabilities)
	}
	wire := decodeEnvelopeResult[struct {
		Capabilities map[string]bool `json:"capabilities"`
	}](t, raw)
	if !wire.Capabilities["request_interceptor_omit_body_after"] {
		t.Fatal("registration must opt out of the after-auth request body")
	}
	if !wire.Capabilities["response_interceptor_omit_request_bodies"] {
		t.Fatal("registration must opt out of response request bodies")
	}
	if !wire.Capabilities["stream_chunk_omit_request_bodies_on_header_init"] {
		t.Fatal("registration must opt out of stream header-init request bodies")
	}
	for _, capability := range []string{
		"request_interceptor_omit_body_before",
		"request_interceptor_patch_body_before", "request_interceptor_patch_body_after",
		"request_body_patcher_before", "request_body_patcher_after",
	} {
		if wire.Capabilities[capability] {
			t.Fatalf("unexpected capability %q: before-auth requires the full request and metadata", capability)
		}
	}
	rawCapabilities := decodeEnvelopeResult[struct {
		Capabilities map[string]json.RawMessage `json:"capabilities"`
	}](t, raw)
	for _, capability := range []string{
		"session_binding_advisor", "session_binding_outcome_observer", "session_binding_restorer",
	} {
		if _, present := rawCapabilities.Capabilities[capability]; present {
			t.Fatalf("unexpected session-binding capability %q", capability)
		}
	}
}

func TestDefaultPluginConfigHasNoImplicitRules(t *testing.T) {
	cfg := defaultPluginConfig()
	if len(cfg.Rules) != 0 {
		t.Fatalf("default rules = %+v, want none: rules must be opt-in", cfg.Rules)
	}
	compiled, errCompile := compileConfig(cfg)
	if errCompile != nil {
		t.Fatal(errCompile)
	}
	if len(compiled.stripRules) != 0 || len(compiled.injectRules) != 0 {
		t.Fatalf("compiled rules = %+v/%+v, want none", compiled.stripRules, compiled.injectRules)
	}
	if compiled.rules.size() != 0 {
		t.Fatal("sample mappings were enabled without config_path")
	}
}

func TestConfigureLoadsMappingsFromConfigPath(t *testing.T) {
	setTestConfig(t, defaultPluginConfig())
	dir := t.TempDir()
	for name, content := range map[string]string{
		"客户端兼容.json": `{"testin":"fileout"}`,
		"工具名.json":   `{"secret":"public"}`,
		"README.txt": "ignored",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "nested.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := loadReplacementMappings(filepath.Join(dir, "客户端兼容.json")); err == nil {
		t.Fatal("config_path accepted a single JSON file")
	}

	configureForTest(t, pluginConfig{ConfigPath: dir})
	request := callRequestInterceptor(t, "file-config", `{"input":"testin secret"}`)
	if got, want := string(request.Body), `{"input":"fileout public"}`; got != want {
		t.Fatalf("request body = %q, want %q", got, want)
	}
	response := callResponseInterceptor(t, "file-config", `{"output_text":"fileout public"}`)
	if got, want := string(response.Body), `{"output_text":"testin secret"}`; got != want {
		t.Fatalf("response body = %q, want %q", got, want)
	}

	if err := os.WriteFile(filepath.Join(dir, "冲突.json"), []byte(`{"another":"fileout","literal":"客户端兼容_fileout"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	configYAML, err := yaml.Marshal(pluginConfig{ConfigPath: dir})
	if err != nil {
		t.Fatal(err)
	}
	err = configure(lifecycleRequest{ConfigYAML: configYAML, SchemaVersion: rpcSchemaVersion})
	if err == nil || !strings.Contains(err.Error(), "客户端兼容.json") || !strings.Contains(err.Error(), "冲突.json") {
		t.Fatalf("reload did not report both conflicting files: %v", err)
	}
	request = callRequestInterceptor(t, "rejected-directory-reload", `{"input":"testin secret"}`)
	if got, want := string(request.Body), `{"input":"fileout public"}`; got != want {
		t.Fatalf("rejected reload changed the active mappings: %s", got)
	}
}

func TestLoadReplacementMappingsRejectsInvalidFile(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{name: "invalid JSON", content: `{`, want: "parse mapping file"},
		{name: "array", content: `[]`, want: "expected a JSON object"},
		{name: "retired wrapper", content: `{"mappings":{"testin":"testout"}}`, want: "cannot unmarshal object"},
		{name: "non-string value", content: `{"testin":42}`, want: "cannot unmarshal number"},
		{name: "null value", content: `{"testin":null}`, want: "must have a string value"},
		{name: "trailing object", content: `{} {}`, want: "expected a single"},
		{name: "duplicate key", content: `{"testin":"first","testin":"second"}`, want: "duplicate request keyword"},
		{name: "duplicate target in one file", content: `{"first":"same","second":"same"}`, want: "still makes restoration ambiguous"},
		{name: "repeated empty target", content: `{"first":"","second":""}`, want: "upstream must not be empty"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			if errWrite := os.WriteFile(filepath.Join(dir, "config.json"), []byte(test.content), 0o600); errWrite != nil {
				t.Fatal(errWrite)
			}
			_, errLoad := loadReplacementMappings(dir)
			if errLoad == nil || !strings.Contains(errLoad.Error(), test.want) {
				t.Fatalf("loadReplacementMappings error = %v, want substring %q", errLoad, test.want)
			}
		})
	}
}

func TestDefaultMappingDirectory(t *testing.T) {
	if got := defaultPluginConfig().ConfigPath; got != "/CLIProxyAPI/data/keyword-replacer" {
		t.Fatalf("default config_path = %q", got)
	}
	compiled, err := compileConfig(pluginConfig{})
	if err != nil || compiled.configPath != defaultMappingDirectory || compiled.rules.size() != 0 {
		t.Fatalf("empty config = %+v, %v", compiled, err)
	}
}

func TestConfigureRejectsInvalidRules(t *testing.T) {
	tests := []struct {
		name string
		cfg  pluginConfig
		want string
	}{
		{name: "empty request", cfg: pluginConfig{mappings: []replacementRule{{Upstream: "x"}}}, want: "request must not be empty"},
		{name: "empty upstream", cfg: pluginConfig{mappings: []replacementRule{{Request: "x"}}}, want: "upstream must not be empty"},
		{name: "same value", cfg: pluginConfig{mappings: []replacementRule{{Request: "x", Upstream: "x"}}}, want: "must differ"},
		{name: "duplicate request", cfg: pluginConfig{mappings: []replacementRule{{Request: "x", Upstream: "a"}, {Request: "x", Upstream: "b"}}}, want: "duplicate request"},
		{name: "duplicate upstream", cfg: pluginConfig{mappings: []replacementRule{{Request: "x", Upstream: "a"}, {Request: "y", Upstream: "a"}}}, want: "ambiguous"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, errCompile := compileConfig(test.cfg)
			if errCompile == nil || !strings.Contains(errCompile.Error(), test.want) {
				t.Fatalf("compileConfig error = %v, want substring %q", errCompile, test.want)
			}
		})
	}
}

func TestLifecycleNegotiatesSchemaVersion(t *testing.T) {
	for _, method := range []string{pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure} {
		for _, version := range []uint32{11, 12, 13, 14, 15, 16} {
			t.Run(fmt.Sprintf("%s/%d", method, version), func(t *testing.T) {
				setTestConfig(t, defaultPluginConfig())
				raw, _ := json.Marshal(lifecycleRequest{SchemaVersion: version})
				result, err := handleMethod(method, raw)
				if version < minimumRPCSchemaVersion {
					if err == nil {
						t.Fatal("accepted a pre-8.1.20 RPC contract")
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				wantSchema := version
				if wantSchema > rpcSchemaVersion {
					wantSchema = rpcSchemaVersion
				}
				wantOmitResponseBodies := wantSchema >= pluginabi.SchemaVersionResponseInterceptorOmitRequestBodies
				wantOmitStreamBodies := wantSchema >= pluginabi.SchemaVersionStreamChunkHeaderInitOmitRequestBodies
				reg := decodeEnvelopeResult[registration](t, result)
				if reg.SchemaVersion != wantSchema || !reg.Capabilities.RequestInterceptorOmitBodyAfter {
					t.Fatalf("incorrect registration: %+v", reg)
				}
				if reg.Capabilities.ResponseInterceptorOmitRequestBodies != wantOmitResponseBodies ||
					reg.Capabilities.StreamChunkOmitRequestBodiesOnHeaderInit != wantOmitStreamBodies {
					t.Fatalf("schema %d body omission = %+v, want response=%v stream=%v",
						wantSchema, reg.Capabilities, wantOmitResponseBodies, wantOmitStreamBodies)
				}
				// The capabilities use omitempty, so a host below the schema gate
				// must not see the keys at all instead of an explicit false.
				wire := decodeEnvelopeResult[struct {
					Capabilities map[string]json.RawMessage `json:"capabilities"`
				}](t, result)
				for capability, want := range map[string]bool{
					"response_interceptor_omit_request_bodies":        wantOmitResponseBodies,
					"stream_chunk_omit_request_bodies_on_header_init": wantOmitStreamBodies,
				} {
					_, present := wire.Capabilities[capability]
					if present != want {
						t.Fatalf("schema %d capability %q present = %v, want %v", wantSchema, capability, present, want)
					}
				}
			})
		}
	}
}

// optInExampleRules mirrors the optional rules documented in config.example.yaml.
func optInExampleRules() []orderedRule {
	separator := "\n\n"
	return []orderedRule{
		{
			ID:      "remove-sensitive-markers",
			Type:    "strip",
			Scope:   ruleScopeConfig{Models: []string{"gpt-*", "claude-*", "gemini-*"}},
			Target:  "all",
			Pattern: "(?is)<private>.*?</private>",
		},
		{
			ID:        "inject-policy",
			Type:      "inject",
			Scope:     ruleScopeConfig{Models: []string{"*"}, Protocols: []string{"openai-chat", "openai-responses", "claude", "gemini", "interactions"}},
			Target:    "system",
			Text:      "Follow the organization policy.",
			Position:  "append",
			Separator: &separator,
		},
	}
}

func setTestConfig(t *testing.T, cfg pluginConfig) {
	t.Helper()
	compiled, errCompile := compileConfig(cfg)
	if errCompile != nil {
		t.Fatal(errCompile)
	}
	state.mu.Lock()
	previousConfig := state.config.Load()
	previousDirectory := state.mappingDir
	state.mappingDir = mappingDirectoryState{}
	previousActive := state.active
	previousSweep := state.nextSweep
	previousMasks := state.maskOperations.Swap(0)
	previousUnmasks := state.unmaskOperations.Swap(0)
	previousHostSchema := state.hostSchema.Swap(rpcSchemaVersion)
	state.config.Store(&compiled)
	state.active = make(map[string]*requestState)
	state.nextSweep = time.Time{}
	state.mu.Unlock()
	t.Cleanup(func() {
		state.mu.Lock()
		state.config.Store(previousConfig)
		state.hostSchema.Store(previousHostSchema)
		state.mappingDir = previousDirectory
		state.active = previousActive
		state.nextSweep = previousSweep
		state.maskOperations.Store(previousMasks)
		state.unmaskOperations.Store(previousUnmasks)
		state.mu.Unlock()
	})
}

func configureForTest(t *testing.T, cfg pluginConfig) {
	t.Helper()
	if cfg.mappings != nil {
		mappings := make(map[string]string)
		for _, m := range cfg.mappings {
			mappings[m.Request] = m.Upstream
		}
		raw, err := json.Marshal(mappings)
		if err != nil {
			t.Fatal(err)
		}
		cfg.ConfigPath = t.TempDir()
		if err := os.WriteFile(filepath.Join(cfg.ConfigPath, "mappings.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	configYAML, errMarshal := yaml.Marshal(cfg)
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	raw, errMarshal := json.Marshal(lifecycleRequest{ConfigYAML: configYAML, SchemaVersion: pluginabi.SchemaVersion})
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	if _, errConfigure := handleMethod(pluginabi.MethodPluginReconfigure, raw); errConfigure != nil {
		t.Fatal(errConfigure)
	}
}

func callRequestInterceptor(t *testing.T, requestID, body string) pluginapi.RequestInterceptResponse {
	t.Helper()
	raw, errMarshal := json.Marshal(pluginapi.RequestInterceptRequest{RequestID: requestID, SourceFormat: protocolOpenAIResponses, Body: []byte(body)})
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	responseRaw, errHandle := handleMethod(pluginabi.MethodRequestInterceptBefore, raw)
	if errHandle != nil {
		t.Fatal(errHandle)
	}
	return decodeEnvelopeResult[pluginapi.RequestInterceptResponse](t, responseRaw)
}

func callResponseInterceptor(t *testing.T, requestID, body string) pluginapi.ResponseInterceptResponse {
	t.Helper()
	raw, errMarshal := json.Marshal(pluginapi.ResponseInterceptRequest{RequestID: requestID, SourceFormat: protocolOpenAIResponses, Kind: pluginapi.ResponseInterceptKindExecution, Body: []byte(body)})
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	responseRaw, errHandle := handleMethod(pluginabi.MethodResponseInterceptAfter, raw)
	if errHandle != nil {
		t.Fatal(errHandle)
	}
	return decodeEnvelopeResult[pluginapi.ResponseInterceptResponse](t, responseRaw)
}

func complete(t *testing.T, requestID string) {
	t.Helper()
	raw, errMarshal := json.Marshal(pluginapi.RequestCompletion{RequestID: requestID})
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	if _, errHandle := handleMethod(pluginabi.MethodRequestComplete, raw); errHandle != nil {
		t.Fatal(errHandle)
	}
}

func decodeEnvelopeResult[T any](t *testing.T, raw []byte) T {
	t.Helper()
	var response envelope
	if errUnmarshal := json.Unmarshal(raw, &response); errUnmarshal != nil {
		t.Fatal(errUnmarshal)
	}
	if !response.OK {
		t.Fatalf("plugin envelope error: %+v", response.Error)
	}
	var result T
	if errUnmarshal := json.Unmarshal(response.Result, &result); errUnmarshal != nil {
		t.Fatal(errUnmarshal)
	}
	return result
}

func assertClearsBodyHeaders(t *testing.T, got []string) {
	t.Helper()
	for _, header := range bodyDependentHeaders {
		if !slices.Contains(got, header) {
			t.Errorf("clear headers %v does not contain %q", got, header)
		}
	}
}

func activeRequestCount() int {
	state.mu.RLock()
	defer state.mu.RUnlock()
	return len(state.active)
}
