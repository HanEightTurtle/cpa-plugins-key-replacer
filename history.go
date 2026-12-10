package main

import (
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// Cross-request continuation is opt-in through the upstream parent ID and CPA's
// opaque authenticated caller handle. A hot reload creates a new namespace.
type historyScope struct {
	config                                  *compiledConfig
	protocol, caller, model, requestedModel string
}
type historyKey struct {
	historyScope
	id string
}
type historyEntry struct {
	matcher *keywordMatcher
	expires time.Time
}

const maxHistoryEntries = 1024

var history = struct {
	sync.Mutex
	entries map[historyKey]historyEntry
}{entries: make(map[historyKey]historyEntry)}

func continuation(req pluginapi.RequestInterceptRequest, root map[string]any, cfg *compiledConfig) (historyScope, string) {
	var key string
	switch req.SourceFormat {
	case protocolOpenAIResponses:
		key = "previous_response_id"
	case protocolInteractions:
		key = "previous_interaction_id"
	default:
		return historyScope{}, ""
	}
	scope := historyScope{config: cfg, protocol: req.SourceFormat, caller: req.CallerScope, model: req.Model, requestedModel: req.RequestedModel}
	return scope, responseID(root[key])
}

// Some CPA HTTP executors strip previous_response_id. An independent Responses
// execution can inherit only when its upstream actually confirms the parent.
func (t *requestTurn) confirmParent(parent string) {
	if parent != "" && parent == t.parent {
		t.restore = t.restore.inherit(t.history.lookup(parent))
	}
}

func (s historyScope) lookup(id string) *keywordMatcher {
	if s.caller == "" || id == "" {
		return nil
	}
	key := historyKey{s, id}
	history.Lock()
	defer history.Unlock()
	entry, exists := history.entries[key]
	if exists && time.Now().Before(entry.expires) {
		return entry.matcher
	}
	delete(history.entries, key)
	return nil
}

func (s historyScope) remember(id string, matcher *keywordMatcher) {
	if s.caller == "" || id == "" || matcher == nil {
		return
	}
	now := time.Now()
	history.Lock()
	defer history.Unlock()
	key := historyKey{s, id}
	if _, exists := history.entries[key]; !exists && len(history.entries) >= maxHistoryEntries {
		var oldest historyKey
		var first time.Time
		for k, entry := range history.entries {
			if !entry.expires.After(now) {
				delete(history.entries, k)
			} else if first.IsZero() || entry.expires.Before(first) {
				oldest, first = k, entry.expires
			}
		}
		if len(history.entries) >= maxHistoryEntries {
			delete(history.entries, oldest)
		}
	}
	history.entries[key] = historyEntry{matcher, now.Add(requestIdleTTL)}
}

func (t *requestTurn) observeInteraction(root map[string]any, kind string, stream bool) {
	obj, wrapped := asMap(root["interaction"])
	if !wrapped {
		obj = root
	}
	if wrapped || !stream || strings.HasPrefix(kind, "interaction.") {
		if id := responseID(obj["id"]); id != "" {
			t.interactionID = id
		}
	}
	if obj["status"] == "failed" || obj["status"] == "cancelled" {
		return
	}
	if !stream || kind == "interaction.complete" || kind == "interaction.completed" || kind == "interaction.done" {
		t.history.remember(t.interactionID, t.restore)
	}
}
