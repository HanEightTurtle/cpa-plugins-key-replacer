package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
)

const maxDeltaTailBytes = 4096

type deltaChannel struct {
	id, field   string
	index, part int
}

type responseText struct {
	stats              *usageStats
	abandonedArguments bool
	assembledArguments bool
	turn               *requestTurn
	changed            bool
	restored           bool
}

func restorePayload(id, protocol string, headers http.Header, raw []byte, stream bool, index int) ([]byte, bool) {
	s := lookupRequest(id)
	if s == nil || !supportsProtocol(protocol) || binaryMedia(headers) || protocol == protocolSpeech {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(raw) == 0 {
		if stream && s.hasChunk && index == s.chunkIndex+1 {
			s.chunkIndex = index
		}
		return nil, false
	}
	responses := protocol == protocolOpenAIResponses
	if s.config.rules == nil || !responses && (s.current == nil || s.current.restore == nil) {
		return nil, false
	}
	if stream {
		if s.hasChunk && index != s.chunkIndex+1 {
			s.config.stats.note("stream_gap")
			pending := s.wire.pending
			if len(s.wire.fieldPrefix) != 0 {
				pending = append(pending, s.wire.fieldPrefix...)
				pending = append(pending, raw...)
			} else if len(pending) != 0 {
				framed, _, _ := s.wire.framing.frame(raw, responses)
				pending = append(pending, framed...)
			}
			if len(s.wire.metadata) != 0 {
				if len(pending) == 0 {
					pending = raw
				}
				pending = append(s.wire.metadata, pending...)
			}
			if len(s.wire.queued.original) != 0 {
				if len(pending) == 0 {
					pending = raw
				}
				pending = append(s.wire.queued.original, pending...)
			}
			s.clearTails()
			s.wire = sseStream{}
			if len(pending) != 0 {
				s.chunkIndex = index
				return pending, false
			}
		}
		s.chunkIndex, s.hasChunk = index, true
	}
	modified := false
	staged := len(s.wire.queued.original) > 0
	delivery := sseDelivery{
		stats:     s.config.stats,
		waiting:   func() bool { return staged && s.waitingArguments() },
		interrupt: s.interruptSSE,
		restored:  &modified,
	}
	delivery.observe = func(snapshot sseResponseSnapshot, kind string) {
		if s.observeSnapshot(snapshot, kind) && staged {
			delivery.aborted = true
		}
	}
	rewrite := func(data []byte, event string) []byte {
		if bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
			delivery.aborted = delivery.aborted || delivery.waiting()
			s.clearTails()
			return nil
		}
		root, err := decodeJSONObject(data)
		if err != nil {
			// A wire fragment can contain unobserved text. Do not join deltas across it.
			s.config.stats.note("response_parse")
			delivery.aborted = delivery.aborted || delivery.waiting()
			s.clearTails()
			return nil
		}
		kind := stringValue(root["type"])
		if kind == "" {
			kind = stringValue(root["event_type"])
		}
		if kind == "" {
			kind = event
		}
		t := s.current
		if responses && stream {
			t = s.responseTurn(root, kind)
		}
		if t == nil {
			s.config.stats.note("unknown_turn")
			return nil
		}
		if t.format.protocol != "" && t.format.protocol != protocol {
			return nil
		}
		if responses {
			if stream {
				_, parent := responseIDs(root)
				t.confirmParent(parent)
			} else {
				t.confirmParent(responseID(root["previous_response_id"]))
			}
		}
		priorArgumentBytes := t.arguments.bytes
		w := responseText{turn: t, stats: s.config.stats}
		if t.restore != nil {
			w.document(root, protocol, kind, stream)
		}
		staged = staged || t.arguments.bytes > priorArgumentBytes
		delivery.assembled = delivery.assembled || w.assembledArguments
		if responses && stream {
			delivery.aborted = s.observeResponseEvent(root, kind, t) && staged || delivery.aborted
		} else if responses && root["status"] != "failed" && root["status"] != "cancelled" {
			t.history.remember(responseID(root["id"]), t.restore)
		} else if protocol == protocolInteractions {
			t.observeInteraction(root, kind, stream)
		}
		delivery.aborted = delivery.aborted || staged && w.abandonedArguments
		if !w.changed {
			return nil
		}
		encoded, err := marshalPayload(root)
		if err != nil {
			return nil
		}
		modified = modified || w.restored
		return encoded
	}
	var body []byte
	var drop bool
	trimmed := bytes.TrimSpace(raw)
	pendingSSE := len(s.wire.pending) != 0 || len(s.wire.metadata) != 0 || len(s.wire.fieldPrefix) != 0 || s.wire.oversized
	switch {
	case stream && !pendingSSE && bytes.Equal(trimmed, []byte("[DONE]")):
		queued := s.wire.queued
		s.wire.queued = sseQueuedOutput{}
		s.wire.snapshot = sseResponseSnapshot{}
		openLine := s.wire.framing.headLen != 0 || s.wire.framing.afterCR
		s.wire.framing, s.wire.name = sseFraming{}, ""
		s.clearTails()
		var out []byte
		if queued.restored && len(queued.rewritten) != 0 {
			// The queued frames already carry restored text; releasing the
			// originals here would expose aliases the plugin has already fixed.
			out = append(out, queued.rewritten...)
			modified = true
		} else {
			out = append(out, queued.original...)
		}
		if openLine {
			out = append(out, '\n', '\n')
		}
		if len(out) != 0 {
			body = append(out, raw...)
			drop = false
		}
	case stream && (pendingSSE || s.wire.snapshot.id != "" || looksLikeSSE(raw)):
		s.wire.responses = responses
		body, drop = s.wire.chunk(raw, rewrite, &delivery)
	default:
		body = rewrite(raw, "")
	}
	if modified {
		s.config.stats.recordRestore()
	}
	return body, drop
}

func (s *requestState) waitingArguments() bool {
	if s.current != nil && s.current.arguments.bytes != 0 {
		return true
	}
	for _, t := range s.byID {
		if t.arguments.bytes != 0 {
			return true
		}
	}
	return false
}

func (s *requestState) interruptSSE() {
	if s.current != nil {
		s.current.tails = nil
		s.current.arguments.stopRewriting()
	}
	for _, t := range s.byID {
		t.tails = nil
		t.arguments.stopRewriting()
	}
}

func (s *requestState) clearTails() {
	if s.current != nil {
		s.current.tails = nil
		s.current.arguments.reset()
	}
	for _, t := range s.byID {
		t.tails = nil
		t.arguments.reset()
	}
}

func (w *responseText) field(object map[string]any, key string) {
	if transformStringField(object, key, roleAssistant, "all", w.full) {
		w.changed = true
	}
}

func (w *responseText) full(text string) string {
	updated := w.turn.restore.replace(text, nil)
	w.restored = w.restored || updated != text
	return updated
}

func (w *responseText) delta(object map[string]any, key string, channel deltaChannel) {
	text, ok := object[key].(string)
	if !ok || text == "" {
		return
	}
	channel.field += "/" + key
	prior := w.turn.tails[channel]
	var observer deltaObserver
	out, tail := w.turn.restore.scanDelta(prior, text, nil, true, &observer)
	if observer.prefixConflict {
		w.stats.note("prefix_conflict")
	}
	// The client already has these bytes. Forgetting the overlap only
	// forgoes a possible future match, so limits never affect delivery.
	if tail == "" || len(tail) > maxDeltaTailBytes || len(channel.id) > 256 {
		if tail != "" {
			w.stats.note("tail_limit")
		}
		delete(w.turn.tails, channel)
	} else if prior != "" || len(w.turn.tails) < 128 {
		if w.turn.tails == nil {
			w.turn.tails = make(map[deltaChannel]string)
		}
		w.turn.tails[channel] = strings.Clone(tail)
	} else {
		w.stats.note("tail_limit")
	}
	if out != text {
		w.restored = true
		object[key] = out
		w.changed = true
	}
}

func (w *responseText) discardArguments() {
	w.abandonedArguments = w.abandonedArguments || w.turn.arguments.bytes != 0
	w.turn.arguments.reset()
}

func (w *responseText) discardArgument(key deltaChannel) {
	if w.turn.arguments.open[key] != nil {
		w.abandonedArguments = true
	}
	w.turn.arguments.finish(key)
}

func (w *responseText) closeBlock(index int) {
	for key := range w.turn.arguments.open {
		if key.index == index {
			w.discardArgument(key)
		}
	}
	for key := range w.turn.tails {
		if key.index == index {
			delete(w.turn.tails, key)
		}
	}
}

func fieldIndex(object map[string]any, key string, fallback int) int {
	if n, ok := object[key].(json.Number); ok {
		if i, err := strconv.Atoi(string(n)); err == nil {
			return i
		}
	}
	return fallback
}

func eachObject(value any, visit func(int, map[string]any)) {
	items, _ := asSlice(value)
	for i, item := range items {
		if object, ok := asMap(item); ok {
			visit(i, object)
		}
	}
}

func (w *responseText) parts(object map[string]any, key string) {
	w.changed = transformContentField(object, key, roleAssistant, "all", w.full) || w.changed
}

func (w *responseText) part(part map[string]any) {
	_, changed := transformContentValue(part, roleAssistant, "all", w.full)
	w.changed = w.changed || changed
}

func (w *responseText) document(root map[string]any, protocol, kind string, stream bool) {
	switch protocol {
	case protocolOpenAIChat:
		eachObject(root["choices"], func(i int, choice map[string]any) {
			ch := deltaChannel{id: stringValue(root["id"]), index: fieldIndex(choice, "index", i)}
			message, _ := asMap(choice["message"])
			w.changed = transformChatMessage(message, roleAssistant, "all", w.full) || w.changed
			w.changed = w.tools().chatCalls(message) || w.changed
			if stream {
				w.delta(choice, "text", ch)
				delta, _ := asMap(choice["delta"])
				for _, key := range []string{"content", "refusal", "reasoning_content", "reasoning"} {
					w.delta(delta, key, ch)
				}
				eachObject(delta["content"], func(_ int, part map[string]any) { w.part(part) })
				legacy, _ := asMap(delta["function_call"])
				w.argumentDelta(legacy, "arguments", deltaChannel{index: ch.index, field: "function_call"})
				eachObject(delta["tool_calls"], func(j int, call map[string]any) {
					key := deltaChannel{index: ch.index, part: fieldIndex(call, "index", j), field: "tool_calls"}
					fn, _ := asMap(call["function"])
					w.argumentDelta(fn, "arguments", key)
					custom, _ := asMap(call["custom"])
					w.delta(custom, "input", key)
				})
			} else {
				w.field(choice, "text")
			}
			if choice["finish_reason"] != nil {
				w.closeBlock(ch.index)
			}
		})
	case protocolOpenAIResponses:
		w.responses(root, kind)
	case protocolClaude:
		w.claudeContent(root)
		index := fieldIndex(root, "index", 0)
		switch kind {
		case "message_start":
			w.turn.tails = nil
			w.discardArguments()
			message, _ := asMap(root["message"])
			w.claudeContent(message)
		case "content_block_start":
			w.closeBlock(index)
			block, _ := asMap(root["content_block"])
			switch block["type"] {
			case "text":
				w.delta(block, "text", deltaChannel{index: index})
			default:
				w.changed = w.tools().claudeBlock(block) || w.changed
			}
		case "content_block_delta":
			delta, _ := asMap(root["delta"])
			switch delta["type"] {
			case "text_delta":
				w.delta(delta, "text", deltaChannel{index: index})
			case "input_json_delta":
				w.argumentDelta(delta, "partial_json", deltaChannel{index: index, field: "tool_use"})
			}
		case "content_block_stop":
			w.closeBlock(index)
		case "message_stop", "error":
			w.turn.tails = nil
			w.discardArguments()
		}
	case protocolGemini:
		eachObject(root["candidates"], func(i int, candidate map[string]any) {
			index := fieldIndex(candidate, "index", i)
			content, _ := asMap(candidate["content"])
			eachObject(content["parts"], func(j int, part map[string]any) {
				w.changed = w.tools().geminiPart(part) || w.changed
				fn := geminiFunction(part, "functionCall", "function_call")
				w.geminiArgumentParts(fn, deltaChannel{index: index, part: j, field: "partialArgs"}, stream)
				if stream {
					ch := deltaChannel{index: index, part: j}
					if part["thought"] == true {
						ch.field = "thought"
					}
					w.delta(part, "text", ch)
				} else {
					w.field(part, "text")
				}
			})
			if geminiFinished(candidate) {
				w.closeBlock(index)
			}
		})
	case protocolInteractions:
		w.interactions(root, kind)
	}
}

func (w *responseText) tools() toolFields {
	return toolFields{target: "all", text: w.full, calls: true}
}

func (w *responseText) claudeContent(message map[string]any) {
	w.parts(message, "content")
	eachObject(message["content"], func(_ int, block map[string]any) {
		w.changed = w.tools().claudeBlock(block) || w.changed
	})
}

func geminiFinished(candidate map[string]any) bool {
	for _, field := range []string{"finishReason", "finish_reason"} {
		switch reason := candidate[field].(type) {
		case string:
			switch strings.ToUpper(strings.TrimSpace(reason)) {
			case "", "0", "FINISH_REASON_UNSPECIFIED", "CONTINUATION":
			default:
				return true
			}
		case json.Number:
			if reason != "0" {
				return true
			}
		}
	}
	return false
}

func (w *responseText) responses(root map[string]any, kind string) {
	restoreItem := func(_ int, item map[string]any) {
		_, changed := transformResponsesInput(item, roleAssistant, "all", w.full)
		w.changed = w.tools().responsesItem(item) || changed || w.changed
	}
	obj := root
	if response, ok := asMap(root["response"]); ok {
		obj = response
	}
	eachObject(obj["output"], restoreItem)
	w.field(obj, "output_text")
	ch := deltaChannel{id: stringValue(root["item_id"]), index: fieldIndex(root, "output_index", 0),
		part: fieldIndex(root, "content_index", fieldIndex(root, "summary_index", 0)), field: strings.TrimSuffix(kind, ".delta")}
	switch kind {
	case "response.output_text.delta", "response.refusal.delta", "response.reasoning_text.delta", "response.reasoning_summary_text.delta",
		"response.custom_tool_call_input.delta":
		w.delta(root, "delta", ch)
	case "response.output_text.done", "response.reasoning_text.done", "response.reasoning_summary_text.done":
		w.field(root, "text")
	case "response.refusal.done":
		w.field(root, "refusal")
	case "response.function_call_arguments.delta", "response.mcp_call_arguments.delta":
		w.argumentDelta(root, "delta", responseArgumentChannel(root, ch.field))
	case "response.function_call_arguments.done", "response.mcp_call_arguments.done":
		w.changed = transformArgumentField(root, "arguments", w.full) || w.changed
		w.discardArgument(responseArgumentChannel(root, strings.TrimSuffix(kind, ".done")))
	case "response.custom_tool_call_input.done":
		w.field(root, "input")
	case "response.content_part.added", "response.content_part.done", "response.reasoning_summary_part.added", "response.reasoning_summary_part.done":
		part, _ := asMap(root["part"])
		w.part(part)
	case "response.output_item.added", "response.output_item.done":
		item, _ := asMap(root["item"])
		restoreItem(0, item)
		if kind == "response.output_item.done" {
			index := fieldIndex(root, "output_index", -1)
			id := responseID(item["id"])
			for key := range w.turn.arguments.open {
				if index >= 0 && key.index == index || id != "" && key.id == id {
					w.discardArgument(key)
				}
			}
		}
	}
}

func responseArgumentChannel(root map[string]any, field string) deltaChannel {
	key := deltaChannel{field: field, index: fieldIndex(root, "output_index", -1)}
	if key.index == -1 {
		key.id = stringValue(root["item_id"])
	}
	return key
}

func (w *responseText) interactions(root map[string]any, kind string) {
	obj := root
	if interaction, ok := asMap(root["interaction"]); ok {
		obj = interaction
	}
	if steps, ok := asSlice(obj["steps"]); ok {
		_, changed := transformInteractionsInput(steps, roleAssistant, "all", w.full)
		w.changed = w.changed || changed
	}
	w.changed = w.tools().interactions(obj["steps"]) || w.changed
	w.parts(obj, "outputs")
	w.changed = w.tools().interactions(obj["outputs"]) || w.changed
	index := fieldIndex(root, "index", 0)
	switch kind {
	case "step.start":
		w.closeBlock(index)
		step, _ := asMap(root["step"])
		_, changed := transformInteractionsInput(step, roleAssistant, "all", w.full)
		w.changed = w.tools().interactions(step) || w.changed || changed
	case "step.delta", "content.delta":
		delta, _ := asMap(root["delta"])
		switch delta["type"] {
		case "arguments_delta":
			w.argumentDelta(delta, "arguments", deltaChannel{index: index, field: "function_call"})
		case "function_result":
			w.changed = w.tools().interactions(delta) || w.changed
		case "text":
			w.delta(delta, "text", deltaChannel{index: index})
		case "thought_summary":
			content, _ := asMap(delta["content"])
			w.delta(content, "text", deltaChannel{index: index, field: "thought"})
		}
	case "step.stop":
		w.closeBlock(index)
	case "interaction.complete", "interaction.completed", "interaction.done", "interaction.failed", "error":
		w.turn.tails = nil
		w.discardArguments()
	}
}
