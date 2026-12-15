package main

import "strings"

// The argument stream is separate from the SSE transport. Each slot belongs to
// one protocol tool call. Deliver the opening delimiter immediately so even a
// truncated call remains visibly incomplete. Keep all event IDs and ordering.
// The closing JSON delimiter lets delta-only clients receive the final arguments
// in an ordinary delta, even for protocols without a final argument snapshot.
const (
	maxArgumentBytes    = 1 << 20
	maxArgumentChannels = 128
	// maxRequestArgumentBytes bounds what every turn of one CPA request may
	// hold together. The per-turn limit alone multiplies by maxOpenTurns.
	maxRequestArgumentBytes = 8 << 20
)

// argumentBudget is shared by all turns of one request state.
type argumentBudget struct{ used int }

type argumentStream struct {
	data            []byte
	parts           []any
	partsSize       int
	spelling        string
	callID          string
	depth           int
	emitted         int
	quoted, escaped bool
	budget          *argumentBudget
}

type argumentStreams struct {
	open      map[deltaChannel]*argumentStream
	bytes     int
	exhausted bool
}

func (a *argumentStream) ended(chunk string) bool {
	for i := 0; i < len(chunk); i++ {
		c := chunk[i]
		if a.quoted {
			switch {
			case a.escaped:
				a.escaped = false
			case c == '\\':
				a.escaped = true
			case c == '"':
				a.quoted = false
			}
			continue
		}
		switch c {
		case '"':
			a.quoted = true
		case '{', '[':
			a.depth++
		case '}', ']':
			a.depth--
			if a.depth <= 0 {
				return true
			}
		}
	}
	return false
}

func (streams *argumentStreams) finish(key deltaChannel) {
	if current := streams.open[key]; current != nil {
		streams.bytes -= len(current.data) + current.partsSize
		streams.release(current)
	}
	delete(streams.open, key)
}

func (streams *argumentStreams) release(current *argumentStream) {
	if current == nil || current.budget == nil {
		return
	}
	current.budget.used -= len(current.data) + current.partsSize
	if current.budget.used < 0 {
		current.budget.used = 0
	}
}

func (streams *argumentStreams) add(current *argumentStream, size int) {
	streams.bytes += size
	if current.budget != nil {
		current.budget.used += size
	}
}

// reset drops every buffered call and returns its budget to the request.
func (streams *argumentStreams) reset() {
	for key, current := range streams.open {
		if current != nil {
			streams.bytes -= len(current.data) + current.partsSize
			streams.release(current)
		}
		delete(streams.open, key)
	}
	streams.bytes, streams.exhausted = 0, false
}

// The staged SSE frames already contain these bytes. Keep only routing
// markers so later deltas cannot complete an assembly across unknown data.
func (streams *argumentStreams) stopRewriting() {
	for key, current := range streams.open {
		streams.release(current)
		streams.open[key] = nil
	}
	streams.bytes = 0
}

// nil marks a passthrough channel. After reaching the slot limit, leave new
// channels alone until the turn ends rather than starting midway through one.
func (streams *argumentStreams) channel(key deltaChannel, budget *argumentBudget) *argumentStream {
	if current, known := streams.open[key]; known {
		return current
	}
	if len(streams.open) >= maxArgumentChannels || budget != nil && budget.used >= maxRequestArgumentBytes {
		streams.exhausted = true
	}
	if streams.exhausted || len(key.id) > 512 {
		return nil
	}
	if streams.open == nil {
		streams.open = make(map[deltaChannel]*argumentStream)
	}
	current := &argumentStream{budget: budget}
	streams.open[key] = current
	return current
}

func (w *responseText) argumentDelta(obj map[string]any, field string, key deltaChannel) {
	part, ok := obj[field].(string)
	if !ok || part == "" {
		return
	}
	streams := &w.turn.arguments
	if _, known := streams.open[key]; !known {
		trimmed := strings.TrimLeft(part, " \t\r\n")
		if trimmed == "" || trimmed[0] != '{' && trimmed[0] != '[' {
			return
		}
	}
	current := streams.channel(key, w.turn.budget)
	if current == nil {
		if _, known := streams.open[key]; !known {
			w.stats.note("tool_limit")
		}
		return
	}
	if current.ended(part) {
		joined := part
		if len(current.data) != 0 {
			joined = string(current.data) + part
			w.assembledArguments = true
		}
		restored, valid := transformToolJSON(joined, w.full)
		if !valid {
			w.stats.note("tool_parse")
		}
		if current.emitted != 0 {
			// Re-encoding can compact whitespace, but always preserves the
			// container type whose opener we already delivered.
			restored = strings.TrimLeft(restored, " \t\r\n")[1:]
		}
		streams.finish(key)
		if restored != part {
			obj[field] = restored
			w.changed = true
		}
		return
	}
	if len(part) > maxArgumentBytes-streams.bytes {
		w.stats.note("tool_limit")
		if len(current.data) != 0 {
			obj[field] = string(current.data[current.emitted:]) + part
			w.changed = true
			w.assembledArguments = true
		}
		streams.finish(key)
		streams.open[key] = nil
		return
	}
	emit := ""
	if len(current.data) == 0 {
		current.emitted = len(part) - len(strings.TrimLeft(part, " \t\r\n")) + 1
		emit = part[:current.emitted]
	}
	current.data = append(current.data, part...)
	streams.add(current, len(part))
	if emit != part {
		obj[field] = emit
		w.changed = true
		w.assembledArguments = true
	}
}
