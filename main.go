package main

/*
#include <stdint.h>
#include <stdlib.h>
#include <limits.h>

typedef struct {
	void* ptr;
	size_t len;
} cliproxy_buffer;

typedef int (*cliproxy_host_call_fn)(void*, const char*, const uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_host_free_fn)(void*, size_t);

typedef struct {
	uint32_t abi_version;
	void* host_ctx;
	cliproxy_host_call_fn call;
	cliproxy_host_free_fn free_buffer;
} cliproxy_host_api;

typedef const cliproxy_host_api cliproxy_const_host_api;
typedef int (*cliproxy_plugin_call_fn)(const char*, const uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_plugin_free_fn)(void*, size_t);
typedef void (*cliproxy_plugin_shutdown_fn)(void);

typedef struct {
	uint32_t abi_version;
	cliproxy_plugin_call_fn call;
	cliproxy_plugin_free_fn free_buffer;
	cliproxy_plugin_shutdown_fn shutdown;
} cliproxy_plugin_api;

extern int cliproxyPluginCall(char*, uint8_t*, size_t, cliproxy_buffer*);
extern void cliproxyPluginFree(void*, size_t);
extern void cliproxyPluginShutdown(void);

static inline int cliproxy_call(const char* method, const uint8_t* request, size_t len, cliproxy_buffer* response) {
	return cliproxyPluginCall((char*)method, (uint8_t*)request, len, response);
}

static inline void cliproxy_set_plugin_api(cliproxy_plugin_api* plugin, uint32_t abi_version) {
	plugin->abi_version = abi_version;
	plugin->call = cliproxy_call;
	plugin->free_buffer = cliproxyPluginFree;
	plugin->shutdown = cliproxyPluginShutdown;
}
*/
import "C"

import (
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

//go:embed VERSION
var embeddedVersion string

var pluginVersion = strings.TrimSpace(embeddedVersion)

const (
	pluginID     = "keyword-replacer"
	pluginAuthor = "HanEightTurtle"
	// CPA rejects a registration whose metadata omits the repository, so this
	// field must stay a URL even for a private or local-only repository.
	pluginRepository = "https://github.com/HanEightTurtle/cpa-plugins-key-replacer"
	// minimumRPCSchemaVersion keeps the binary loadable on CPA v8.1.20, while
	// rpcSchemaVersion is the newest contract compiled into the plugin. The
	// registration reports the lower of the host and plugin schema versions so
	// a v8.1.21 or newer host gets schema 13 request-body omission and a
	// v8.1.20 host keeps the schema 12 contract. v8.1.29 raised the newest
	// schema to 15 and v8.1.30 raised it to 16 for optional session-binding
	// capabilities this plugin does not declare.
	minimumRPCSchemaVersion uint32 = 12
	rpcSchemaVersion               = pluginabi.SchemaVersion
)

var bodyDependentHeaders = []string{"Content-Length", "Content-MD5", "ETag"}

var configFileMu sync.Mutex

var state = pluginState{active: make(map[string]*requestState)}

type pluginState struct {
	config           atomic.Pointer[compiledConfig]
	hostSchema       atomic.Uint32
	mappingDir       mappingDirectoryState // guarded by configFileMu
	maskOperations   atomic.Uint64
	unmaskOperations atomic.Uint64

	mu        sync.RWMutex
	active    map[string]*requestState
	nextSweep time.Time
}

func init() {
	compiled, err := compileConfig(defaultPluginConfig())
	if err != nil {
		panic(err)
	}
	state.config.Store(&compiled)
}

type pluginConfig struct {
	Rules          []orderedRule `json:"rules" yaml:"rules"`
	ConfigPath     string        `json:"config_path" yaml:"config_path"`
	mappings       []replacementRule
	mappingSources map[string]string
}

type replacementRule struct {
	Request  string
	Upstream string
}

func (rule replacementRule) validate() error {
	switch {
	case strings.TrimSpace(rule.Request) == "":
		return fmt.Errorf("request must not be empty")
	case strings.TrimSpace(rule.Upstream) == "":
		return fmt.Errorf("upstream must not be empty")
	case strings.ContainsRune(rule.Request, '\x00') || strings.ContainsRune(rule.Upstream, '\x00'):
		return fmt.Errorf("must not contain NUL bytes")
	case rule.Request == rule.Upstream:
		return fmt.Errorf("request and upstream values must differ")
	}
	return nil
}

type compiledConfig struct {
	stats          *usageStats
	configPath     string
	ruleDigest     [sha256.Size]byte
	rules          *keywordMatcher
	stripRules     []compiledStripRule
	injectRules    []compiledInjectRule
	mappingSources map[string]string
}

type compiledRule struct {
	request  string
	upstream string
}

type envelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *envelopeError  `json:"error,omitempty"`
}

type envelopeError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type lifecycleRequest struct {
	ConfigYAML    []byte `json:"config_yaml"`
	SchemaVersion uint32 `json:"schema_version"`
}

type registration struct {
	SchemaVersion uint32                 `json:"schema_version"`
	Metadata      pluginapi.Metadata     `json:"metadata"`
	Capabilities  registrationCapability `json:"capabilities"`
}

type registrationCapability struct {
	RequestInterceptor                       bool `json:"request_interceptor"`
	RequestInterceptorOmitBodyAfter          bool `json:"request_interceptor_omit_body_after,omitempty"`
	RequestLifecyclePlugin                   bool `json:"request_lifecycle_plugin"`
	ResponseInterceptor                      bool `json:"response_interceptor"`
	ResponseInterceptorOmitRequestBodies     bool `json:"response_interceptor_omit_request_bodies,omitempty"`
	StreamChunkInterceptor                   bool `json:"response_stream_interceptor"`
	StreamChunkOmitRequestBodiesOnHeaderInit bool `json:"stream_chunk_omit_request_bodies_on_header_init,omitempty"`
	ManagementAPI                            bool `json:"management_api"`
}

func main() {}

//export cliproxy_plugin_init
func cliproxy_plugin_init(host *C.cliproxy_const_host_api, plugin *C.cliproxy_plugin_api) C.int {
	if host == nil || plugin == nil || host.abi_version != C.uint32_t(pluginabi.ABIVersion) {
		return 1
	}
	C.cliproxy_set_plugin_api(plugin, C.uint32_t(pluginabi.ABIVersion))
	return 0
}

//export cliproxyPluginCall
func cliproxyPluginCall(method *C.char, request *C.uint8_t, requestLen C.size_t, response *C.cliproxy_buffer) (status C.int) {
	if response == nil {
		return 1
	}
	*response = C.cliproxy_buffer{}
	defer func() {
		if recover() != nil {
			writeResponse(response, errorEnvelope("plugin_panic", "plugin call panicked"))
			status = 1
		}
	}()
	if method == nil || *method == 0 {
		writeResponse(response, errorEnvelope("invalid_method", "method is required"))
		return 1
	}
	if requestLen > C.INT_MAX || requestLen != 0 && request == nil {
		writeResponse(response, errorEnvelope("invalid_request", "invalid request buffer or length"))
		return 1
	}

	var requestBytes []byte
	if request != nil && requestLen > 0 {
		requestBytes = C.GoBytes(unsafe.Pointer(request), C.int(requestLen))
	}
	raw, errHandle := handleMethod(C.GoString(method), requestBytes)
	if errHandle != nil {
		writeResponse(response, errorEnvelope("plugin_error", errHandle.Error()))
		return 1
	}
	if writeResponse(response, raw) {
		return 0
	}
	return 1
}

//export cliproxyPluginFree
func cliproxyPluginFree(ptr unsafe.Pointer, length C.size_t) {
	if ptr != nil {
		C.free(ptr)
	}
	_ = length
}

//export cliproxyPluginShutdown
func cliproxyPluginShutdown() {
	clearActiveRequests()
	_ = state.config.Load().stats.flush()
	flushRetiredUsage()
}

func handleMethod(method string, request []byte) ([]byte, error) {
	switch method {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		var req lifecycleRequest
		if len(request) > 0 {
			if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
				return nil, errUnmarshal
			}
		}
		if errConfigure := configure(req); errConfigure != nil {
			return nil, errConfigure
		}
		return okEnvelope(pluginRegistration())
	case pluginabi.MethodPluginShutdown:
		cliproxyPluginShutdown()
		return okEnvelope(struct{}{})
	case pluginabi.MethodRequestInterceptBefore:
		return interceptBeforeAuth(request)
	case pluginabi.MethodRequestInterceptAfter:
		return okEnvelope(pluginapi.RequestInterceptResponse{})
	case pluginabi.MethodResponseInterceptAfter:
		return interceptResponse(request)
	case pluginabi.MethodResponseInterceptStreamChunk:
		return interceptStreamChunk(request)
	case pluginabi.MethodRequestComplete:
		return completeRequest(request)
	case pluginabi.MethodManagementRegister:
		return registerManagement()
	case pluginabi.MethodManagementHandle:
		return handleManagement(request)
	default:
		return errorEnvelope("unknown_method", "unknown method: "+method), nil
	}
}

// The plugin ships no implicit rules. Injecting policy text or stripping
// markers is a decision for the operator, so both former built-ins now live in
// config.example.yaml as opt-in examples.
func defaultPluginConfig() pluginConfig {
	return pluginConfig{ConfigPath: defaultMappingDirectory}
}

func configure(req lifecycleRequest) error {
	if req.SchemaVersion < minimumRPCSchemaVersion {
		return fmt.Errorf("%s requires host schema version %d or newer", pluginID, minimumRPCSchemaVersion)
	}
	state.hostSchema.Store(req.SchemaVersion)

	configFileMu.Lock()
	defer configFileMu.Unlock()

	cfg := defaultPluginConfig()
	if len(req.ConfigYAML) > 0 {
		if errUnmarshal := yaml.Unmarshal(req.ConfigYAML, &cfg); errUnmarshal != nil {
			return errUnmarshal
		}
	}
	cfg.ConfigPath = mappingDirectory(cfg.ConfigPath)
	current := state.config.Load()
	defer func() {
		if state.config.Load().stats != current.stats {
			current.stats.retireForSwitch()
		}
	}()
	lock, err := lockMappingDirectory(cfg.ConfigPath)
	if err == nil {
		defer lock.close()
	}
	var snapshot mappingEditorSnapshot
	if err == nil {
		snapshot, err = readMappingEditorSnapshot(cfg.ConfigPath, lock)
	}
	if err != nil {
		if current.configPath == cfg.ConfigPath && state.mappingDir.present && mappingDirectoryGone(cfg.ConfigPath, err) {
			return mappingDirectoryMissing(cfg.ConfigPath)
		}
		return err
	}
	if snapshot.dirInfo == nil && state.mappingDir.registered {
		if current.configPath != cfg.ConfigPath {
			return fmt.Errorf("new mapping directory %q is missing", cfg.ConfigPath)
		}
		if state.mappingDir.present {
			return mappingDirectoryMissing(cfg.ConfigPath)
		}
	}
	var counts mappingCounts
	cfg.mappings, cfg.mappingSources, counts, err = snapshot.mergeDisk()
	if err != nil {
		return err
	}
	compiled, err := compileConfig(cfg)
	if err != nil {
		return err
	}
	if err := snapshot.checkUnchanged(); err != nil {
		return err
	}

	snapshot.recordLoad(counts)
	if current.configPath == compiled.configPath {
		compiled.stats = current.stats
	}
	compiled.stats.attach(cfg.ConfigPath)
	publishConfig(&compiled)
	if err := snapshot.finishRecovery(); err != nil {
		return err
	}
	return nil
}

func compileConfig(cfg pluginConfig) (compiledConfig, error) {
	stripRules, injectRules, errRules := compileOrderedRules(cfg.Rules)
	if errRules != nil {
		return compiledConfig{}, errRules
	}
	// Fingerprint decoded rules so formatting-only reloads keep their identity.
	definition, err := json.Marshal(cfg.Rules)
	if err != nil {
		return compiledConfig{}, err
	}
	base := compiledConfig{stats: newUsageStats(), configPath: mappingDirectory(cfg.ConfigPath), ruleDigest: sha256.Sum256(definition), stripRules: stripRules, injectRules: injectRules}
	return base.withMappings(cfg.mappings, cfg.mappingSources)
}

// The CPA watcher can reconfigure a plugin with identical settings while a
// conversation is in flight. Only a real change starts a new history scope.
// Both writers hold configFileMu.
func publishConfig(next *compiledConfig) {
	current := state.config.Load()
	if current != nil && current.configPath == next.configPath && current.ruleDigest == next.ruleDigest &&
		current.rules.sameRules(next.rules) && sameMappingSources(current.mappingSources, next.mappingSources) {
		return
	}
	state.config.Store(next)
}

func (cfg compiledConfig) withMappings(replacements []replacementRule, sources map[string]string) (compiledConfig, error) {
	rules := make([]compiledRule, 0, len(replacements))
	seenRequests := make(map[string]struct{}, len(replacements))
	seenUpstreams := make(map[string]struct{}, len(replacements))
	for index, rawRule := range replacements {
		if err := rawRule.validate(); err != nil {
			return compiledConfig{}, fmt.Errorf("mappings[%d]: %w", index, err)
		}
		if _, exists := seenRequests[rawRule.Request]; exists {
			return compiledConfig{}, fmt.Errorf("duplicate request keyword %q", rawRule.Request)
		}
		if _, exists := seenUpstreams[rawRule.Upstream]; exists {
			return compiledConfig{}, fmt.Errorf("duplicate upstream keyword %q makes restoration ambiguous", rawRule.Upstream)
		}
		seenRequests[rawRule.Request] = struct{}{}
		seenUpstreams[rawRule.Upstream] = struct{}{}
		rules = append(rules, compiledRule{request: rawRule.Request, upstream: rawRule.Upstream})
	}

	cfg.rules = newMatcher(rules)
	cfg.mappingSources = sources
	return cfg, nil
}

func pluginRegistration() registration {
	schemaVersion := state.hostSchema.Load()
	if schemaVersion == 0 || schemaVersion > rpcSchemaVersion {
		schemaVersion = rpcSchemaVersion
	}
	capabilities := registrationCapability{
		RequestInterceptor: true,
		// The after-auth hook is a no-op; only the before-auth hook needs the body.
		RequestInterceptorOmitBodyAfter: true,
		RequestLifecyclePlugin:          true,
		ResponseInterceptor:             true,
		StreamChunkInterceptor:          true,
		ManagementAPI:                   true,
	}
	// Both hooks only read the response/chunk body and cached turn state;
	// original and rewritten request bodies are not needed after the
	// before-auth hook. Each capability keeps its own SDK threshold so a host
	// that raises one schema gate without the other is still handled correctly.
	if schemaVersion >= pluginabi.SchemaVersionResponseInterceptorOmitRequestBodies {
		capabilities.ResponseInterceptorOmitRequestBodies = true
	}
	if schemaVersion >= pluginabi.SchemaVersionStreamChunkHeaderInitOmitRequestBodies {
		capabilities.StreamChunkOmitRequestBodiesOnHeaderInit = true
	}
	return registration{
		SchemaVersion: schemaVersion,
		Metadata: pluginapi.Metadata{
			Name:             pluginID,
			Version:          pluginVersion,
			Author:           pluginAuthor,
			GitHubRepository: pluginRepository,
			ConfigFields: []pluginapi.ConfigField{
				{
					Name:        "config_path",
					Type:        pluginapi.ConfigFieldTypeString,
					Default:     defaultMappingDirectory,
					Description: "Container-visible mapping directory.",
				},
			},
		},
		Capabilities: capabilities,
	}
}

func interceptBeforeAuth(raw []byte) ([]byte, error) {
	var req pluginapi.RequestInterceptRequest
	if errUnmarshal := json.Unmarshal(raw, &req); errUnmarshal != nil {
		return nil, errUnmarshal
	}
	response, err := processRequest(req)
	if err != nil {
		return nil, err
	}
	return okEnvelope(response)
}

func interceptResponse(raw []byte) ([]byte, error) {
	var req pluginapi.ResponseInterceptRequest
	if errUnmarshal := json.Unmarshal(raw, &req); errUnmarshal != nil {
		return nil, errUnmarshal
	}
	if req.Kind != pluginapi.ResponseInterceptKindExecution || shouldSkipRequest(req.Metadata) {
		return okEnvelope(pluginapi.ResponseInterceptResponse{})
	}
	body, _ := restorePayload(req.RequestID, req.SourceFormat, req.ResponseHeaders, req.Body, false, 0)
	return okEnvelope(pluginapi.ResponseInterceptResponse{Body: body, ClearHeaders: changedBodyHeaders(body)})
}

func interceptStreamChunk(raw []byte) ([]byte, error) {
	var req pluginapi.StreamChunkInterceptRequest
	if errUnmarshal := json.Unmarshal(raw, &req); errUnmarshal != nil {
		return nil, errUnmarshal
	}
	if shouldSkipRequest(req.Metadata) {
		return okEnvelope(pluginapi.StreamChunkInterceptResponse{})
	}
	if req.ChunkIndex == pluginapi.StreamChunkHeaderInitIndex {
		return okEnvelope(pluginapi.StreamChunkInterceptResponse{ClearHeaders: streamInitHeaders(req)})
	}
	body, drop := restorePayload(req.RequestID, req.SourceFormat, req.ResponseHeaders, req.Body, true, req.ChunkIndex)
	return okEnvelope(pluginapi.StreamChunkInterceptResponse{Body: body, DropChunk: drop, ClearHeaders: changedBodyHeaders(body)})
}

func completeRequest(raw []byte) ([]byte, error) {
	var completion pluginapi.RequestCompletion
	if errUnmarshal := json.Unmarshal(raw, &completion); errUnmarshal != nil {
		return nil, errUnmarshal
	}
	finishRequest(completion.RequestID, completion.CompletedAt)
	return okEnvelope(struct{}{})
}

func changedBodyHeaders(body []byte) []string {
	if len(body) == 0 {
		return nil
	}
	return bodyDependentHeaders
}

func okEnvelope(v any) ([]byte, error) {
	raw, errMarshal := json.Marshal(v)
	if errMarshal != nil {
		return nil, errMarshal
	}
	return json.Marshal(envelope{OK: true, Result: raw})
}

func errorEnvelope(code, message string) []byte {
	raw, errMarshal := json.Marshal(envelope{OK: false, Error: &envelopeError{Code: code, Message: message}})
	if errMarshal != nil {
		return []byte(`{"ok":false,"error":{"code":"plugin_error","message":"encode error"}}`)
	}
	return raw
}

func writeResponse(response *C.cliproxy_buffer, raw []byte) bool {
	if len(raw) == 0 || len(raw) > C.INT_MAX {
		return false
	}
	ptr := C.CBytes(raw)
	if ptr == nil {
		return false
	}
	response.ptr = ptr
	response.len = C.size_t(len(raw))
	return true
}
