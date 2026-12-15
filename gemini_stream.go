package main

import (
	"encoding/json"
	"regexp"
	"strings"
)

func geminiPartialArgs(fn map[string]any) (string, []any) {
	if parts, ok := asSlice(fn["partialArgs"]); ok {
		return "partialArgs", parts
	}
	parts, _ := asSlice(fn["partial_args"])
	return "partial_args", parts
}

func geminiContinues(obj map[string]any) bool {
	return obj["willContinue"] == true || obj["will_continue"] == true
}

// Paths are routing metadata. Only rewrite values at unambiguous business
// paths; leave unfamiliar path escapes and protocol identifiers to the SDK.
var geminiPathSegment = regexp.MustCompile(`^(?:\.([^.[\x00-\x1F]+)|\[([0-9]+)\]|\["([^"\\]*)"\]|\['([^'\\]*)'\])`)

func geminiBusinessPath(path string) bool {
	if len(path) < 2 || len(path) > 512 || path[0] != '$' {
		return false
	}
	for path = path[1:]; path != ""; {
		segment := geminiPathSegment.FindStringSubmatch(path)
		if segment == nil {
			return false
		}
		for _, key := range segment[1:] {
			if protectedToolKey(key) {
				return false
			}
		}
		path = path[len(segment[0]):]
	}
	return true
}

// Native Gemini streams can interleave fragments of several strings in one
// function call. Preserve their paths, scalar types and continuation markers.
func transformGeminiStrings(parts []any, transform func(string) string) bool {
	if len(parts) == 0 {
		return false
	}
	type fragment struct {
		object map[string]any
		key    string
	}
	pending := make(map[string][]fragment)
	changed := false
	finish := func(path string) {
		fragments := pending[path]
		if len(fragments) == 0 {
			return
		}
		delete(pending, path)
		var text strings.Builder
		for _, f := range fragments {
			text.WriteString(stringValue(f.object[f.key]))
		}
		value := text.String()
		if updated := transform(value); updated != value {
			for _, f := range fragments {
				f.object[f.key] = ""
			}
			last := fragments[len(fragments)-1]
			last.object[last.key] = updated
			changed = true
		}
	}
	lastPath := ""
	for _, raw := range parts {
		part, _ := asMap(raw)
		path := stringValue(part["jsonPath"])
		if path == "" {
			path = stringValue(part["json_path"])
		}
		if path == "" {
			if !geminiContinues(part) {
				finish(lastPath)
			}
			continue
		}
		key := "stringValue"
		if _, ok := part[key].(string); !ok {
			key = "string_value"
		}
		if _, ok := part[key].(string); ok {
			lastPath = path
			if geminiBusinessPath(path) {
				pending[path] = append(pending[path], fragment{part, key})
			}
		}
		if !geminiContinues(part) {
			finish(path)
		}
	}
	for path := range pending {
		finish(path)
	}
	return changed
}

func (w *responseText) geminiArgumentParts(fn map[string]any, slot deltaChannel, stream bool) {
	field, parts := geminiPartialArgs(fn)
	streams := &w.turn.arguments
	current, known := streams.open[slot]
	if fn == nil {
		if known {
			// Upstream abandoned the call and moved on. Release the slot so
			// one dangling partialArgs cannot withhold the rest of the stream.
			w.discardArgument(slot)
			streams.open[slot] = nil
		}
		return
	}
	// Vertex can interrupt a call and start another in the same candidate/part.
	id := responseID(fn["id"])
	if current != nil && id != "" && current.callID != "" && current.callID != id {
		w.discardArgument(slot)
		current, known = nil, false
	}
	if parts == nil && !known {
		return
	}
	if known && current == nil {
		if !geminiContinues(fn) {
			streams.finish(slot)
		}
		return
	}
	if !stream || !geminiContinues(fn) {
		if current != nil {
			if parts == nil {
				field = current.spelling
			}
			parts = append(current.parts, parts...)
			fn[field] = parts
			streams.finish(slot)
			w.changed = true
			w.assembledArguments = true
		}
		if !streams.exhausted || known {
			w.changed = transformGeminiStrings(parts, w.full) || w.changed
		}
		return
	}
	current = streams.channel(slot, w.turn.budget)
	if current == nil {
		if !known {
			w.stats.note("tool_limit")
		}
		return
	}
	if id != "" {
		current.callID = id
	}
	current.spelling = field
	wire, _ := json.Marshal(parts)
	if len(wire) > maxArgumentBytes-streams.bytes || len(current.parts)+len(parts) > 4096 {
		w.stats.note("tool_limit")
		if len(current.parts) != 0 {
			fn[field] = append(current.parts, parts...)
			w.changed = true
			w.assembledArguments = true
		}
		streams.finish(slot)
		streams.open[slot] = nil
		return
	}
	current.parts = append(current.parts, parts...)
	current.partsSize += len(wire)
	streams.add(current, len(wire))
	if len(parts) != 0 {
		fn[field] = []any{}
		w.changed = true
		w.assembledArguments = true
	}
}
