package main

import (
	"bytes"
	"crypto/sha256"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	maxActiveRequests = 4096
	requestIdleTTL    = 30 * time.Minute
	maxOpenTurns      = 128
)

type requestFormat struct {
	protocol, model, requestedModel string
}

// No request body is retained. Replays of the original can be recomputed from
// their supplied bytes and the immutable configuration pinned to this lifecycle.
type requestTurn struct {
	original, rewritten            [sha256.Size]byte
	format                         requestFormat
	restore                        *keywordMatcher
	parent, eventID, steerID, lane string
	history                        historyScope
	interactionID                  string
	arguments                      argumentStreams
	budget                         *argumentBudget
	kind                           string
	tails                          map[deltaChannel]string
}

type requestState struct {
	mu         sync.Mutex
	lastSeen   atomic.Int64
	config     *compiledConfig
	scope      historyScope
	initial    *requestTurn
	lastBefore time.Time
	current    *requestTurn
	currentID  string
	hasChunk   bool
	chunkIndex int
	wire       sseStream
	waiting    []*requestTurn
	byID       map[string]*requestTurn
	items      map[string]*requestTurn
	itemsFull  bool
	argBudget  *argumentBudget
	completed  []responseRestore
}

func lookupRequest(id string) *requestState {
	state.mu.RLock()
	s := state.active[id]
	if s != nil {
		s.lastSeen.Store(time.Now().UnixNano())
	}
	state.mu.RUnlock()
	return s
}

func startRequest(id string) *requestState {
	now := time.Now()
	state.mu.Lock()
	defer state.mu.Unlock()
	s := state.active[id]
	if s == nil {
		if !now.Before(state.nextSweep) {
			cutoff := now.Add(-requestIdleTTL).UnixNano()
			for key, entry := range state.active {
				if entry.lastSeen.Load() < cutoff && entry.mu.TryLock() {
					delete(state.active, key)
					entry.mu.Unlock()
				}
			}
			state.nextSweep = now.Add(time.Minute)
		}
		if len(state.active) >= maxActiveRequests {
			return nil
		}
		s = &requestState{config: state.config.Load(), argBudget: &argumentBudget{}}
		state.active[id] = s
	}
	s.lastSeen.Store(now.UnixNano())
	s.lastBefore = now // protected by state.mu, like completion/removal
	return s
}

func finishRequest(id string, completed time.Time) {
	state.mu.Lock()
	if s := state.active[id]; s != nil && (completed.IsZero() || !completed.Before(s.lastBefore)) {
		delete(state.active, id)
	}
	state.mu.Unlock()
}

func clearActiveRequests() {
	state.mu.Lock()
	clear(state.active)
	state.mu.Unlock()
	history.Lock()
	clear(history.entries)
	history.Unlock()
}

func binaryMedia(headers http.Header) bool {
	contentType := headers.Get("Content-Type")
	if contentType == "" {
		for key, values := range headers {
			if strings.EqualFold(key, "Content-Type") && len(values) > 0 {
				contentType = values[0]
				break
			}
		}
	}
	value, _, _ := strings.Cut(contentType, ";")
	media := strings.ToLower(strings.TrimSpace(value))
	switch media {
	case "application/octet-stream", "application/pdf", "application/zip", "application/x-www-form-urlencoded":
		return true
	}
	return strings.HasPrefix(media, "image/") || strings.HasPrefix(media, "audio/") ||
		strings.HasPrefix(media, "video/") || strings.HasPrefix(media, "multipart/")
}

func processRequest(req pluginapi.RequestInterceptRequest) (pluginapi.RequestInterceptResponse, error) {
	if req.RequestID == "" {
		state.config.Load().stats.note("missing_request_id")
		// Fail open: without an ID the plugin can neither mask nor restore, and
		// rejecting the request would be a worse outcome than passing it through.
		return pluginapi.RequestInterceptResponse{}, nil
	}
	if shouldSkipRequest(req.Metadata) || binaryMedia(req.Headers) {
		return pluginapi.RequestInterceptResponse{}, nil
	}
	protocol := req.SourceFormat
	if !supportsProtocol(protocol) {
		return pluginapi.RequestInterceptResponse{}, nil
	}
	doc := bytes.TrimSpace(req.Body)
	if len(doc) == 0 || doc[0] != '{' {
		state.config.Load().stats.note("request_parse")
		return pluginapi.RequestInterceptResponse{}, nil
	}
	format := requestFormat{req.SourceFormat, req.Model, req.RequestedModel}
	root, err := decodeJSONObject(doc)
	if err != nil {
		// A body the plugin cannot parse is not a reason to fail the turn.
		state.config.Load().stats.note("request_parse")
		return pluginapi.RequestInterceptResponse{}, nil
	}
	if !state.config.Load().rewritesAnything() {
		// Keep the plugin free when nothing is configured, and avoid tracking
		// turns that could never be restored.
		return pluginapi.RequestInterceptResponse{}, nil
	}
	s := startRequest(req.RequestID)
	if s == nil {
		state.config.Load().stats.note("request_capacity")
		// At capacity the request still goes upstream untouched rather than
		// surfacing a 503 for a purely cosmetic rewrite.
		return pluginapi.RequestInterceptResponse{}, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	hash := sha256.Sum256(req.Body)
	kind := stringValue(root["type"])
	responses := protocol == protocolOpenAIResponses
	followup := responses && (kind == "response.create" || kind == "response.append" || kind == "response.steer")
	eventID := responseID(root["event_id"])
	replay := s.initial
	if followup {
		// On a bound connection the executor intercepts each explicit frame once.
		// Only an identified, still-open submission can be a hook replay.
		replay = s.submittedEvent(eventID)
	}
	if replay != nil {
		switch hash {
		case replay.rewritten:
			return pluginapi.RequestInterceptResponse{}, nil
		case replay.original:
			body, _, err := rewriteRequest(root, replay.format, s.config, nil)
			return pluginapi.RequestInterceptResponse{Body: body, ClearHeaders: changedBodyHeaders(body)}, err
		}
		if !followup {
			// Another interceptor may have edited our original HTTP payload.
			return pluginapi.RequestInterceptResponse{}, nil
		}
	}
	if followup && len(s.waiting)+len(s.byID) >= maxOpenTurns {
		s.config.stats.note("turn_capacity")
		// Too many overlapping turns: let this frame through untouched instead
		// of breaking the connection with a spurious error status.
		return pluginapi.RequestInterceptResponse{}, nil
	}
	var hits requestHits
	body, matched, err := rewriteRequest(root, format, s.config, &hits)
	if err != nil {
		return pluginapi.RequestInterceptResponse{}, err
	}
	turn := &requestTurn{original: hash, rewritten: hash, format: format, budget: s.argBudget}
	turn.history, turn.parent = continuation(req, root, s.config)
	if followup {
		turn.kind = kind
		turn.lane = responseID(root["stream_id"])
		turn.eventID = eventID
	}
	if body != nil {
		turn.rewritten = sha256.Sum256(body)
	}
	if len(matched) > 0 {
		for i := range matched {
			matched[i].request, matched[i].upstream = matched[i].upstream, matched[i].request
		}
		turn.restore = newMatcher(matched)
		s.config.stats.record(s.config, format, hits)
	}
	if protocol == protocolInteractions {
		turn.restore = turn.restore.inherit(turn.history.lookup(turn.parent))
	}
	if s.current == nil && len(s.byID) == 0 {
		s.scope = turn.history
		s.current = turn
	}
	if !followup {
		s.initial = turn
	}
	if responses && s.config.rules != nil {
		s.waiting = append(s.waiting, turn)
	}
	return pluginapi.RequestInterceptResponse{Body: body, ClearHeaders: changedBodyHeaders(body)}, nil
}

func (s *requestState) submittedEvent(id string) *requestTurn {
	if id != "" {
		for _, turn := range s.waiting {
			if turn.eventID == id {
				return turn
			}
		}
		for _, turn := range s.byID {
			if turn.eventID == id {
				return turn
			}
		}
	}
	return nil
}

func streamInitHeaders(req pluginapi.StreamChunkInterceptRequest) []string {
	s := lookupRequest(req.RequestID)
	if s == nil || !supportsProtocol(req.SourceFormat) || binaryMedia(req.ResponseHeaders) || req.SourceFormat == protocolSpeech {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// A bootstrap retry starts a new stream at chunk zero.
	s.hasChunk = false
	s.wire = sseStream{}
	s.clearTails()
	if (s.current != nil && s.current.restore != nil) || (req.SourceFormat == protocolOpenAIResponses && s.config.rules != nil) {
		return bodyDependentHeaders
	}
	return nil
}
