package main

import "slices"

type responseRestore struct {
	id      string
	matcher *keywordMatcher
}

// A bound Responses websocket has one CPA RequestID. response.created binds
// a submitted turn to an upstream response ID. Deltas may only carry item_id.
func (s *requestState) responseTurn(root map[string]any, kind string) *requestTurn {
	id, parent := responseIDs(root)
	lane := responseID(root["stream_id"])
	if lane == "" {
		response, _ := asMap(root["response"])
		lane = responseID(response["stream_id"])
	}
	switch kind {
	case "response.steer.accepted", "response.steer.pending", "response.steer.failed":
		s.observeSteer(root, kind)
		return nil
	case "error", "response.failed":
		// CPA's local rejections carry the submitted ID inside error.
		failure, _ := asMap(root["error"])
		eventID := stringValue(failure["event_id"])
		if eventID == "" && (kind == "error" || s.byID[id] == nil) {
			eventID = stringValue(root["event_id"])
		}
		if eventID != "" {
			if eventID = responseID(eventID); eventID != "" {
				if t := s.takeSubmitted("", eventID, lane); t != nil && s.current == t {
					s.current = nil
				}
			}
			return nil
		}
	}
	if t := s.byID[id]; t != nil {
		return t
	}
	if kind == "response.created" {
		t := s.takeSubmitted(parent, "", lane)
		if t != nil {
			if parent == "" {
				parent = t.parent
			}
		} else {
			if parent == "" && len(s.byID) <= 1 {
				parent = s.currentID
			}
			if inherited := s.previousRestore(parent); inherited != nil {
				t = &requestTurn{history: s.scope, parent: parent, lane: lane, restore: inherited, budget: s.argBudget}
			}
		}
		s.currentID = id
		if t != nil {
			t.restore = t.restore.inherit(s.previousRestore(parent))
			// The CPA executor assigns every accepted steer for this parent
			// to the same successor, including an explicit tool-result continuation.
			s.waiting = slices.DeleteFunc(s.waiting, func(other *requestTurn) bool {
				if parent == "" || other.kind != "response.steer" || other.steerID == "" || other.parent != parent || lane != "" && other.lane != lane {
					return false
				}
				t.restore = t.restore.inherit(other.restore)
				return true
			})
			s.current = t
			if id != "" && len(s.byID) < maxOpenTurns {
				if s.byID == nil {
					s.byID = make(map[string]*requestTurn)
				}
				s.byID[id] = t
			}
		}
		return t
	}
	itemID := responseID(root["item_id"])
	if itemID == "" {
		item, _ := asMap(root["item"])
		itemID = responseID(item["id"])
	}
	if t, known := s.items[itemID]; known && id == "" {
		if t != nil {
			if lane == "" || t.lane == "" || t.lane == lane {
				return t
			}
			return nil
		}
		if lane == "" {
			if kind == "response.output_item.done" {
				delete(s.items, itemID)
			}
			return nil
		}
	}
	if kind == "error" || kind == "response.failed" {
		// Rejection before response.created consumes a submitted create. An
		// unlabelled error while another turn runs has no safe association.
		if id != "" || len(s.byID) == 0 {
			if t := s.takeSubmitted(parent, "", lane); t != nil {
				return t
			}
		} else if len(s.waiting) != 0 {
			return nil
		}
	}
	// An explicit unknown response ID cannot be resolved through another
	// response's lane. An unlabelled overlapping item needs its own binding.
	if id != "" && len(s.byID) != 0 || lane == "" && len(s.byID) > 1 {
		if kind == "response.output_item.added" {
			s.bindItem(itemID, nil)
		}
		return nil
	}
	if lane != "" {
		var found *requestTurn
		for _, turn := range s.byID {
			if lane == turn.lane {
				if found != nil {
					return nil
				}
				found = turn
			}
		}
		return found
	}
	if itemID != "" && s.itemsFull {
		return nil
	}
	for _, t := range s.byID {
		return t
	}
	return s.current
}

// A nil binding keeps an ambiguous item from being assigned to the last
// remaining turn later. At capacity, require known item or response IDs.
func (s *requestState) bindItem(id string, t *requestTurn) {
	if id == "" {
		return
	}
	if previous, known := s.items[id]; known {
		if previous != t {
			s.items[id] = nil
		}
		return
	}
	if len(s.items) >= 1024 {
		s.itemsFull = true
		return
	}
	if s.items == nil {
		s.items = make(map[string]*requestTurn)
	}
	s.items[id] = t
}

func (s *requestState) previousRestore(id string) *keywordMatcher {
	if id == "" {
		return nil
	}
	if t := s.byID[id]; t != nil {
		return t.restore
	}
	for i := len(s.completed) - 1; i >= 0; i-- {
		if s.completed[i].id == id {
			return s.completed[i].matcher
		}
	}
	return nil
}

func responseID(value any) string {
	id := stringValue(value)
	if len(id) > 512 {
		return ""
	}
	return id
}

func responseIDs(root map[string]any) (id, parent string) {
	response, _ := asMap(root["response"])
	id = responseID(response["id"])
	if id == "" {
		id = responseID(root["response_id"])
	}
	return id, responseID(response["previous_response_id"])
}

func (s *requestState) takeSubmitted(parent, eventID, lane string) *requestTurn {
	selected := -1
	for i, t := range s.waiting {
		if lane != "" && t.lane != lane {
			continue
		}
		if eventID != "" {
			if t.eventID == eventID {
				selected = i
				break
			}
			continue
		}
		// The executor binds explicit creates FIFO before an automatic
		// successor produced by steering its parent.
		if parent != "" && t.parent != "" && parent != t.parent {
			continue
		}
		if t.kind != "response.steer" {
			selected = i
			break
		}
		if selected < 0 && t.steerID != "" {
			selected = i
		}
	}
	if selected < 0 {
		return nil
	}
	t := s.waiting[selected]
	s.waiting = slices.Delete(s.waiting, selected, selected+1)
	return t
}

func (s *requestState) observeSteer(root map[string]any, kind string) {
	if kind == "response.steer.pending" {
		return
	}
	steer, _ := asMap(root["steer"])
	id, parent := responseID(steer["id"]), responseID(steer["previous_response_id"])
	if parent == "" {
		parent = s.currentID
	}
	selected := -1
	for i, turn := range s.waiting {
		if turn.kind != "response.steer" {
			continue
		}
		if id != "" && turn.steerID == id {
			selected = i
			break
		}
		if selected < 0 && turn.steerID == "" && (parent == "" || turn.parent == "" || turn.parent == parent) {
			selected = i
		}
	}
	if selected < 0 {
		return
	}
	if kind == "response.steer.failed" {
		s.waiting = slices.Delete(s.waiting, selected, selected+1)
	} else {
		s.waiting[selected].steerID = id
		if s.waiting[selected].parent == "" {
			s.waiting[selected].parent = parent
		}
	}
}

func (s *requestState) observeResponseEvent(root map[string]any, kind string, t *requestTurn) (abandonedArguments bool) {
	switch kind {
	case "response.output_item.added", "response.output_item.done":
		item, _ := asMap(root["item"])
		id := responseID(item["id"])
		if kind == "response.output_item.done" {
			delete(s.items, id)
		} else {
			s.bindItem(id, t)
		}
	case "response.completed", "response.done", "response.failed", "response.incomplete", "response.cancelled", "error":
		id, _ := responseIDs(root)
		if id == "" {
			for boundID, turn := range s.byID {
				if turn == t {
					id = boundID
					break
				}
			}
		}
		if (kind == "response.completed" || kind == "response.done" || kind == "response.incomplete") && s.byID[id] == t && t.restore != nil {
			if len(s.completed) == maxOpenTurns {
				s.completed = slices.Delete(s.completed, 0, 1)
			}
			s.completed = append(s.completed, responseRestore{id, t.restore})
			t.history.remember(id, t.restore)
		}
		delete(s.byID, id)
		for item, turn := range s.items {
			if turn == t {
				delete(s.items, item)
			}
		}
		t.tails = nil
		abandonedArguments = t.arguments.bytes != 0
		t.arguments = argumentStreams{}
		if s.current == t {
			// Keep the last created ID for implicit automatic successors.
			s.current = nil
		}
	}
	return abandonedArguments
}
