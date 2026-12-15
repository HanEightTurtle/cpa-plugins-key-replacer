package main

import (
	"bytes"
	"encoding/json"
)

func sseLine(raw []byte) (line []byte, width int) {
	end := bytes.IndexAny(raw, "\r\n")
	if end < 0 {
		return raw, len(raw)
	}
	width = end + 1
	if raw[end] == '\r' && width < len(raw) && raw[width] == '\n' {
		width++
	}
	return raw[:end], width
}

// Keep event names, comments, non-data fields and line endings intact.
// Joined data lines form one SSE event. If they change, put the compact
// JSON on its first data line; the remaining empty data lines are whitespace.
func rewriteSSE(raw []byte, event string, rewrite func([]byte, string) []byte) ([]byte, string) {
	type span struct{ start, end int }
	var fields []span
	var out bytes.Buffer
	last := 0
	flush := func() {
		if len(fields) == 0 {
			event = ""
			return
		}
		first := fields[0]
		data := raw[first.start:first.end]
		if len(fields) > 1 {
			var joined bytes.Buffer
			for i, field := range fields {
				if i > 0 {
					joined.WriteByte('\n')
				}
				joined.Write(raw[field.start:field.end])
			}
			data = joined.Bytes()
		}
		if changed := rewrite(data, event); changed != nil {
			for i, field := range fields {
				out.Write(raw[last:field.start])
				if i == 0 {
					out.Write(changed)
				}
				last = field.end
			}
		}
		fields = fields[:0]
		event = ""
	}
	for pos := 0; pos < len(raw); {
		line, width := sseLine(raw[pos:])
		switch {
		case len(line) == 0:
			flush()
		case bytes.HasPrefix(line, []byte("event:")):
			name := bytes.TrimSpace(line[len("event:"):])
			event = ""
			if len(name) <= 128 {
				event = string(name)
			}
		case bytes.HasPrefix(line, []byte("data:")):
			start := len("data:")
			if start < len(line) && line[start] == ' ' {
				start++
			}
			fields = append(fields, span{pos + start, pos + len(line)})
		}
		pos += width
	}
	// A host may send the event name and its data line as separate chunks.
	if len(fields) > 0 {
		flush()
	}
	if last == 0 {
		return nil, event
	}
	out.Write(raw[last:])
	return out.Bytes(), event
}

// CPA executors can return either arbitrary wire fragments or Scanner lines
// without their terminators. Keep the field and JSON nesting across calls, even
// while forwarding an oversized event without retaining its contents.
const (
	maxPendingSSE = 1 << 20
	// Ambiguous boundaries are capped separately: each one costs an offset even
	// when it carries very few bytes, and an unbounded list would outgrow the
	// payload it describes.
	maxSSEBreaks = 4096
)

type sseStream struct {
	name        string
	pending     []byte
	fieldPrefix []byte
	metadata    []byte // empty metadata awaiting the classification of a following data line
	oversized   bool
	responses   bool
	framing     sseFraming
	breaks      []uint32 // offsets in pending; capped by maxSSEBreaks
	trial       sseFraming
	queued      sseQueuedOutput
	snapshot    sseResponseSnapshot
}

type sseField uint8

const (
	ssePartial sseField = iota
	sseData
	sseEvent
	sseControl
	sseComment
	sseOther
)

func fieldAtStart(raw []byte) sseField {
	switch {
	case bytes.HasPrefix(raw, []byte("data:")):
		return sseData
	case bytes.HasPrefix(raw, []byte("event:")):
		return sseEvent
	case bytes.HasPrefix(raw, []byte(":")):
		return sseComment
	case bytes.HasPrefix(raw, []byte("id:")), bytes.HasPrefix(raw, []byte("retry:")):
		return sseControl
	default:
		return sseOther
	}
}

func looksLikeSSE(raw []byte) bool {
	raw = bytes.TrimLeft(raw, " \t\r\n")
	for _, prefix := range []string{"data:", "event:", "id:", "retry:", ":"} {
		if bytes.HasPrefix(raw, []byte(prefix)) || bytes.HasPrefix([]byte(prefix), raw) {
			return true
		}
	}
	return false
}

type sseFraming struct {
	// Only the beginning of the current line is needed to recognize its field.
	head    [6]byte
	headLen int
	field   sseField
	afterCR bool

	scanner, wire   bool
	hasData         bool
	hasEvent        bool
	dataBeforeEvent bool
	holdingData     bool
	depth           int
	quoted, escape  bool
	maybeKey        bool
	last            byte // last non-whitespace data byte
}

func (f *sseFraming) line(part []byte) {
	for len(part) > 0 && f.field == ssePartial {
		b := part[0]
		part = part[1:]
		f.head[f.headLen] = b
		f.headLen++
		if b == ':' || f.headLen == len(f.head) {
			f.field = fieldAtStart(f.head[:f.headLen])
			if f.field == sseData {
				f.hasData = true
			} else if f.field == sseEvent {
				f.hasEvent = true
			}
		}
	}
	if f.field != sseData {
		return
	}
	for _, b := range part {
		if f.quoted {
			switch {
			case f.escape:
				f.escape = false
			case b == '\\':
				f.escape = true
			case b == '"':
				f.quoted = false
			}
		} else {
			switch b {
			case '"':
				f.quoted = true
				f.maybeKey = f.last == '{' || f.last == ','
			case '{', '[':
				f.depth++
			case '}', ']':
				f.depth--
			case ' ', '\t':
				continue
			}
		}
		f.last = b
	}
}

func (f *sseFraming) completeData() bool {
	return !f.quoted && f.depth == 0 && (f.last == '}' || f.last == ']')
}

// A literal colon can begin the next fragment of a JSON key/value pair. Its
// value may itself be fragmented, so a prefix of any JSON value is sufficient.
func jsonColon(raw []byte) bool {
	value := bytes.TrimLeft(raw[1:], " \t")
	return len(value) == 0 || bytes.IndexByte([]byte("\"{[-0123456789tfn"), value[0]) >= 0
}

// CPA uses a typed data-only event or [DONE] to start a new frame after an
// empty metadata event. An untyped continuation can still use that event name.
func dataEventType(raw []byte) string {
	return ssePayloadType(raw[len("data:"):])
}

func ssePayloadType(payload []byte) string {
	payload = bytes.TrimSpace(payload)
	if bytes.Equal(payload, []byte("[DONE]")) {
		return "[DONE]"
	}
	var event struct{ Type string }
	if len(payload) != 0 && payload[0] == '{' && json.Unmarshal(payload, &event) == nil {
		return event.Type
	}
	return ""
}

func (f *sseFraming) separator(raw []byte) string {
	if f.field == ssePartial || f.field == sseOther || len(raw) == 0 {
		return ""
	}
	next := fieldAtStart(raw)
	if next == sseOther || f.field == sseData && f.quoted {
		return ""
	}
	if f.field == sseData && f.completeData() && (next == sseEvent || next == sseData) {
		if next == sseEvent && f.dataBeforeEvent {
			return "\n"
		}
		return "\n\n"
	}
	if f.field == sseData && f.depth > 0 && next == sseData {
		// Outside a string, "data:" cannot continue a JSON container.
		return "\n"
	}
	if f.field == sseData && f.last == 0 && (next == sseEvent || next == sseData && dataEventType(raw) != "") {
		return "\n\n"
	}
	if next == sseComment && f.field == sseData && f.maybeKey && f.last == '"' && jsonColon(raw) {
		return ""
	}
	// A chunk with an actual line ending is wire data. In particular "data:"
	// inside a fragmented comment or id must stay part of that field.
	if f.wire || !f.scanner && (f.field == sseControl || f.field == sseComment || bytes.IndexAny(raw, "\r\n") >= 0) {
		return ""
	}
	if f.hasData && (f.completeData() || next == sseEvent) {
		return "\n\n"
	}
	return "\n"
}

// A field prefix in a comment/id can be literal text. A colon after a JSON
// key can be its separator or an SSE comment. Keep the original bytes until
// later fields supply evidence of a Scanner event or a physical line ending.
func (s *sseStream) confirmScanner(raw []byte) {
	f := &s.framing
	if s.oversized || f.wire || len(s.pending) == 0 {
		return
	}
	next := fieldAtStart(raw)
	if len(s.breaks) > 0 {
		wire := bytes.IndexAny(raw, "\r\n") >= 0
		nextLine := !wire && s.trial.separator(raw) != ""
		confirmed := nextLine && (next == sseData || s.trial.hasData)
		if f.field == sseData {
			// The next data line supplies the colon required by the JSON key.
			confirmed = next == sseData && bytes.HasPrefix(bytes.TrimLeft(raw[len("data:"):], " \t"), []byte(":"))
		}
		if confirmed {
			joined := make([]byte, 0, len(s.pending)+len(s.breaks))
			var start uint32
			for _, pos := range s.breaks {
				joined = append(joined, s.pending[start:pos]...)
				joined = append(joined, '\n')
				start = pos
			}
			s.pending = append(joined, s.pending[start:]...)
			*f = s.trial
		} else if !wire && f.field != sseData {
			if nextLine {
				if len(s.breaks) >= maxSSEBreaks {
					f.wire = true
					s.breaks = nil
					return
				}
				s.breaks = append(s.breaks, uint32(len(s.pending)))
				s.trial.headLen, s.trial.field = 0, ssePartial
			}
			s.trial.line(raw)
			return
		}
		s.breaks = nil
		return
	}
	if next == sseOther {
		// A continuation of a control value establishes byte fragmentation.
		// Subsequent field-looking text on the same wire line stays literal.
		if !f.scanner && (f.field == sseComment || f.field == sseControl || f.field == sseEvent) {
			f.wire = true
		}
		return
	}
	if bytes.IndexAny(raw, "\r\n") >= 0 {
		return
	}
	control := !f.scanner && (f.field == sseComment || f.field == sseControl)
	if control && f.field == sseComment && next == sseData {
		// A terminal after a standalone heartbeat may be the last callback.
		// Keep arbitrary comment text ambiguous even if it quotes a terminal.
		switch string(bytes.TrimSpace(s.pending[1:])) {
		case "", "keep-alive", "keepalive", "heartbeat", "ping":
			switch dataEventType(raw) {
			case "[DONE]", "response.completed", "response.done", "response.incomplete", "response.failed", "message_stop":
				f.scanner = true
				return
			}
		}
	}
	colon := next == sseComment && f.field == sseData && !f.quoted && f.maybeKey && f.last == '"' && jsonColon(raw)
	if control || colon {
		if len(s.breaks) >= maxSSEBreaks {
			f.wire = true
			s.breaks = nil
			return
		}
		s.breaks, s.trial = append(s.breaks, uint32(len(s.pending))), *f
		s.trial.headLen, s.trial.field, s.trial.scanner = 0, ssePartial, true
		s.trial.line(raw)
	}
}

// Consume real line endings and report the first and last blank line in raw.
// The first ends oversized passthrough. The last separates ready events from
// a tail that may need to be withheld. A split CRLF counts as a single ending.
func (f *sseFraming) scan(raw []byte) (first, last int) {
	for pos := 0; pos < len(raw); {
		if f.afterCR {
			f.afterCR = false
			if raw[pos] == '\n' {
				pos++
				continue
			}
		}
		i := bytes.IndexAny(raw[pos:], "\r\n")
		if i < 0 {
			f.line(raw[pos:])
			break
		}
		f.line(raw[pos : pos+i])
		pos += i
		cr := raw[pos] == '\r'
		pos++
		if cr && pos < len(raw) && raw[pos] == '\n' {
			pos++
			cr = false
		}
		if f.headLen == 0 {
			*f = sseFraming{}
			last = pos
			if first == 0 {
				first = pos
			}
		} else {
			f.headLen, f.field = 0, ssePartial
			f.wire, f.scanner = true, false
		}
		f.afterCR = cr
	}
	return first, last
}

func (f *sseFraming) frame(raw []byte, responses bool) (data []byte, first, last int) {
	before := f.separator(raw)
	if before == "\n\n" {
		*f = sseFraming{scanner: true}
	} else if before == "\n" {
		f.headLen, f.field = 0, ssePartial
		f.scanner, f.wire = true, false
	}
	first, last = f.scan(raw)
	if first > 0 {
		first += len(before)
		last += len(before)
	}
	if before == "\n\n" {
		first = len(before)
		last = max(last, first)
	}
	after := ""
	// An unnamed Responses payload may get its event name in the next chunk.
	// Leave it open for CPA's framer while still delivering the payload at EOF.
	if f.scanner && f.field == sseData && f.completeData() &&
		(!responses || f.hasEvent || fieldAtStart(raw) == sseData && dataEventType(raw) != "") {
		after = "\n\n"
		last = len(before) + len(raw) + len(after)
		if first == 0 {
			first = last
		}
		*f = sseFraming{scanner: true}
	}
	if before == "" && after == "" {
		return raw, first, last
	}
	data = make([]byte, 0, len(before)+len(raw)+len(after))
	data = append(data, before...)
	data = append(data, raw...)
	return append(data, after...), first, last
}

func isCompleteResponsesEventLine(pending, data []byte) bool {
	// Scanner lines omit their terminators. A recognized name can complete
	// data that arrived first; a fragmented name still needs more bytes.
	if at := bytes.LastIndexAny(data, "\r\n"); at >= 0 {
		pending, data = nil, data[at+1:]
	} else {
		pending = pending[bytes.LastIndexAny(pending, "\r\n")+1:]
	}
	if len(pending)+len(data) > 128 {
		return false
	}
	var line [128]byte
	n := copy(line[:], pending)
	n += copy(line[n:], data)
	field, ok := bytes.CutPrefix(bytes.TrimSpace(line[:n]), []byte("event:"))
	if !ok {
		return false
	}
	switch string(bytes.TrimSpace(field)) {
	case "response.created", "response.completed", "response.incomplete", "response.failed", "response.done", "response.cancelled", "response.error", "error":
		return true
	default:
		name := bytes.TrimSpace(field)
		return bytes.HasPrefix(name, []byte("response.")) &&
			(bytes.HasSuffix(name, []byte(".delta")) || bytes.HasSuffix(name, []byte(".done")))
	}
}

// A field name at an ambiguous callback boundary can itself be fragmented.
// JSON literals can share its prefix, so wait for the colon before treating
// a continuation as a new field. SSE permits extension fields.
func responseField(raw []byte, scanned int) (field []byte, partial bool) {
	for i, b := range raw[scanned:] {
		switch {
		case b == ':':
			return raw[:scanned+i], false
		case b >= 'a' && b <= 'z', b >= 'A' && b <= 'Z', b >= '0' && b <= '9', b == '-', b == '_', b == '.':
		default:
			return nil, false
		}
	}
	return nil, len(raw) > 0
}

func (s *sseStream) responsesSeparator(raw []byte, scanned int) (separator string, wait bool, nextData int) {
	f := &s.framing
	emptyData := f.hasData && f.hasEvent && f.last == 0 && (f.field == sseData || f.headLen == 0)
	if !s.responses || s.oversized || !emptyData && !f.dataBeforeEvent {
		return "", false, -1
	}
	line := bytes.TrimLeft(raw, " \t")
	ending, eol := "", 0
	switch {
	case bytes.HasPrefix(line, []byte("\r\n")):
		ending, eol = "\r\n", 2
	case bytes.HasPrefix(line, []byte("\n")):
		ending, eol = "\n", 1
	case bytes.HasPrefix(line, []byte("\r")):
		if len(line) == 1 {
			return "", true, -1
		}
		ending, eol = "\r", 1
	}
	line = bytes.TrimLeft(line[eol:], " \t")
	if emptyData && len(line) == 0 && eol != 0 && f.headLen != 0 {
		return "", true, -1
	}
	field, partial := responseField(line, max(0, scanned-(len(raw)-len(line))))
	scannerEvent := f.scanner && bytes.HasPrefix([]byte("event"), line)
	if partial && (emptyData || f.field == sseData || f.headLen == 0 || scannerEvent) {
		return "", true, -1
	}
	if field == nil {
		return "", false, -1
	}
	if emptyData {
		// An ordinary named event can have multiple data lines, including an
		// empty one. CPA's private metadata can also precede a standalone
		// data callback whose event name is delivered later.
		if bytes.Equal(field, []byte("data")) {
			kind := dataEventType(line)
			if kind == "" || kind == "response.metadata" {
				if s.emptyMetadata() {
					return "", false, len(raw) - len(line)
				}
				return "", false, -1
			}
		}
		switch {
		case eol != 0 && f.headLen != 0:
			return ending, false, -1
		case eol == 0 && f.headLen == 0:
			return "\n", false, -1
		case eol == 0:
			return "\n\n", false, -1
		}
	}
	if f.dataBeforeEvent && eol == 0 && f.headLen != 0 &&
		!bytes.Equal(field, []byte("data")) &&
		(f.field == sseData || f.scanner && bytes.Equal(field, []byte("event"))) {
		return "\n", false, -1
	}
	return "", false, -1
}

func (s *sseStream) emptyMetadata() bool {
	metadata := false
	rewriteSSE(s.pending, s.name, func(_ []byte, event string) []byte {
		metadata = event == "response.metadata" || event == "codex.response.metadata"
		return nil
	})
	return metadata
}

// Keep the empty metadata and the next data line independently until the
// latter has a type or a boundary. An unnamed continuation still belongs to
// the metadata and must go through CPA's private-event filter.
func (s *sseStream) beginMetadataContinuation(prefix []byte) {
	s.metadata = s.pending
	s.metadata = append(s.metadata, prefix...)
	if !bytes.HasSuffix(s.metadata, []byte("\n")) && !bytes.HasSuffix(s.metadata, []byte("\r")) {
		s.metadata = append(s.metadata, '\n')
	}
	s.pending, s.name = nil, ""
	s.framing = sseFraming{}
	s.breaks = nil
}

func (s *sseStream) prependMetadata(data []byte, cut int) ([]byte, int) {
	prefix := s.metadata
	s.metadata = nil
	if cut > 0 {
		first := true
		rewriteSSE(data[:cut], "", func(payload []byte, event string) []byte {
			if first {
				first = false
				if event == "" {
					event = ssePayloadType(payload)
				}
				if event != "" && event != "response.metadata" {
					ending := "\n"
					if bytes.HasSuffix(prefix, []byte("\r\n")) {
						ending = "\r\n"
					} else if bytes.HasSuffix(prefix, []byte("\r")) {
						ending = "\r"
					}
					prefix = append(prefix, ending...)
				}
			}
			return nil
		})
		cut += len(prefix)
	}
	return append(prefix, data...), cut
}

// A nameless payload that contains only a response snapshot can be restored
// without an SSE event name. Other untyped data may acquire its semantics from
// a later event line, so wait until the frame boundary before rewriting it.
func (s *sseStream) responsesDataKind(raw []byte) (unnamed, needsEvent bool, snapshot sseResponseSnapshot) {
	rewriteSSE(raw, s.name, func(payload []byte, event string) []byte {
		if event != "" || ssePayloadType(payload) != "" {
			return nil
		}
		root, err := decodeJSONObject(payload)
		if _, hasEventType := root["event_type"]; err == nil && !hasEventType {
			response, hasResponse := root["response"]
			unnamed = true
			needsEvent = len(root) != 1 || !hasResponse
			if !needsEvent {
				fields, _ := asMap(response)
				snapshot.id, snapshot.parent = responseIDs(root)
				snapshot.lane = responseID(fields["stream_id"])
			}
		}
		return nil
	})
	return
}

// A nil replacement means pass through. Drop only while all bytes are pending.
func (s *sseStream) chunk(raw []byte, rewrite func([]byte, string) []byte, delivery *sseDelivery) ([]byte, bool) {
	if len(s.pending) == 0 && len(s.metadata) == 0 && len(s.fieldPrefix) == 0 && !s.oversized && s.framing.headLen == 0 && len(bytes.Trim(raw, " \t")) == 0 {
		return nil, false
	}
	joinedPrefix := len(s.fieldPrefix) > 0
	scanned := 0
	if joinedPrefix {
		f := &s.framing
		if f.dataBeforeEvent && f.scanner && f.headLen != 0 && f.field != sseData && fieldAtStart(raw) == sseEvent {
			// The deferred bytes finished a Scanner control value. A full
			// event field now starts its own line.
			s.pending = append(s.pending, s.fieldPrefix...)
			f.scan(s.fieldPrefix)
		} else {
			scanned = len(s.fieldPrefix)
			raw = append(s.fieldPrefix, raw...)
		}
		s.fieldPrefix = nil
	}
	f := &s.framing
	separator, wait, nextData := s.responsesSeparator(raw, scanned)
	if wait && len(raw) <= maxPendingSSE-len(s.pending)-len(s.metadata) {
		if scanned == 0 {
			raw = bytes.Clone(raw)
		}
		s.fieldPrefix = raw
		return nil, true
	}
	if nextData >= 0 {
		s.beginMetadataContinuation(raw[:nextData])
		raw = raw[nextData:]
	}
	scannerLine := f.dataBeforeEvent && separator == "\n" && !bytes.ContainsAny(raw, "\r\n")
	if separator != "" {
		raw = append([]byte(separator), raw...)
	}
	s.confirmScanner(raw)
	data, first, cut := f.frame(raw, s.responses)
	if scannerLine {
		f.scanner, f.wire = true, false
	}
	if separator == "\n\n" && !bytes.ContainsAny(raw[len(separator):], "\r\n") &&
		f.field == sseData && f.completeData() && dataEventType(raw[len(separator):]) != "" {
		data = append(bytes.Clone(data), '\n', '\n')
		cut = len(data)
		*f = sseFraming{scanner: true}
	}
	normalized := joinedPrefix || nextData >= 0 || separator != "" || len(data) != len(raw)
	skip := 0
	if s.oversized {
		if first == 0 {
			if normalized {
				return data, false
			}
			return nil, false
		}
		skip = first
		s.oversized = false
	}
	lineEnded := f.headLen == 0 && !f.afterCR
	var snapshot sseResponseSnapshot
	lateEvent := f.dataBeforeEvent && f.hasEvent &&
		(lineEnded || f.scanner && f.field == sseEvent && isCompleteResponsesEventLine(s.pending, data))
	previous := len(s.pending)
	if previous != 0 {
		data = append(s.pending, data...)
		if cut != 0 {
			cut += previous
		}
	}
	if lineEnded && !f.hasData || lateEvent {
		if lateEvent && !lineEnded && f.holdingData {
			data = append(data, '\n', '\n')
		}
		cut = len(data)
	} else if (lineEnded || f.field == sseData) && f.completeData() && cut != len(data) {
		ready := true
		if s.responses && !f.hasEvent && !s.oversized && skip == 0 {
			var needsEvent bool
			f.dataBeforeEvent, needsEvent, snapshot = s.responsesDataKind(data[cut:])
			ready = !needsEvent && (!f.dataBeforeEvent || len(s.metadata) == 0)
			f.holdingData = !ready
			if !ready {
				snapshot = sseResponseSnapshot{}
			}
		}
		if ready {
			cut = len(data)
		}
	}
	if len(s.metadata) != 0 && (cut > 0 || len(data) > maxPendingSSE-len(s.metadata)) {
		data, cut = s.prependMetadata(data, cut)
		normalized = true
	}
	var changed []byte
	if cut > skip {
		s.finishSnapshot(data[skip:cut], delivery)
		changed, s.name = rewriteSSE(data[skip:cut], s.name, rewrite)
		if snapshot.id != "" {
			snapshot.lineOpen = !lineEnded
			s.snapshot = snapshot
		}
	}
	if lateEvent {
		s.name = ""
		*f = sseFraming{scanner: !lineEnded, wire: lineEnded}
	}
	s.pending = nil
	end := cut
	if cut != 0 {
		s.breaks = nil
	}
	switch {
	case len(data)-cut > maxPendingSSE:
		if delivery != nil {
			delivery.stats.note("sse_limit")
		}
		s.oversized = true
		s.name = ""
		s.breaks = nil
		s.snapshot = sseResponseSnapshot{}
		end = len(data)
	case cut < len(data):
		if cut == 0 && previous != 0 {
			s.pending = data
		} else {
			s.pending = bytes.Clone(data[cut:])
		}
	}
	original := data[:end]
	body := original
	if changed != nil {
		if skip > 0 {
			changed = append(bytes.Clone(data[:skip]), changed...)
		}
		body = append(changed, data[cut:end]...)
	}
	if delivery != nil && (s.oversized || delivery.aborted || len(s.queued.original) != 0 || delivery.waiting()) {
		return s.deliver(original, body, delivery)
	}
	if end == 0 {
		return nil, len(data) != 0
	}
	if changed != nil || previous != 0 || normalized || end != len(data) {
		return body, false
	}
	return nil, false
}
