package main

import "bytes"

// A response-only SSE snapshot can be restored and delivered immediately.
// Keep its bounded routing fields until this frame acquires an event name.
type sseResponseSnapshot struct {
	id, parent, lane string
	lineOpen         bool
}

func (s *sseStream) finishSnapshot(raw []byte, delivery *sseDelivery) {
	if s.snapshot.id == "" {
		return
	}
	if s.snapshot.lineOpen {
		// The first ending still belongs to the already delivered data line.
		line, width := sseLine(raw)
		if width == len(line) {
			return
		}
		raw = raw[width:]
		s.snapshot.lineOpen = false
	}
	var event string
	named := false
	for len(raw) > 0 {
		line, width := sseLine(raw)
		if len(line) == 0 {
			if event == "" {
				s.snapshot = sseResponseSnapshot{}
			}
			break
		}
		if bytes.HasPrefix(line, []byte("data:")) {
			s.snapshot = sseResponseSnapshot{}
			return
		}
		if name, ok := bytes.CutPrefix(line, []byte("event:")); ok {
			named = true
			event = ""
			if name = bytes.TrimSpace(name); len(name) <= 128 {
				event = string(name)
			}
		}
		raw = raw[width:]
	}
	if named {
		snapshot := s.snapshot
		s.snapshot = sseResponseSnapshot{}
		if event != "" && delivery != nil && delivery.observe != nil {
			delivery.observe(snapshot, event)
		}
	}
}

func (s *requestState) observeSnapshot(snapshot sseResponseSnapshot, kind string) bool {
	switch kind {
	case "response.created", "response.completed", "response.done", "response.failed",
		"response.incomplete", "response.cancelled", "error":
		root := map[string]any{
			"response": map[string]any{
				"id":                   snapshot.id,
				"previous_response_id": snapshot.parent,
				"stream_id":            snapshot.lane,
			},
		}
		turn := s.responseTurn(root, kind)
		if turn != nil && (turn.format.protocol == "" || turn.format.protocol == protocolOpenAIResponses) {
			turn.confirmParent(snapshot.parent)
			return s.observeResponseEvent(root, kind, turn)
		}
	}
	return false
}
