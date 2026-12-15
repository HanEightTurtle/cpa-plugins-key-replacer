package main

type sseDelivery struct {
	stats     *usageStats
	waiting   func() bool
	interrupt func()
	observe   func(sseResponseSnapshot, string)
	aborted   bool
	assembled bool
	restored  *bool
}

type sseQueuedOutput struct {
	original, rewritten []byte
	restored            bool
}

// Until arguments close, keep the frames that would otherwise expose only
// part of a delta. If a frame passes through uninspected, the original frames
// can still be released ahead of it, with their routing and sequence intact.
func (s *sseStream) deliver(original, rewritten []byte, delivery *sseDelivery) ([]byte, bool) {
	oversized := s.oversized
	waiting := delivery.waiting()
	queued := s.queued
	s.queued = sseQueuedOutput{}
	if oversized {
		delivery.interrupt()
	}
	if !waiting && len(queued.original) == 0 && !delivery.aborted {
		return rewritten, len(rewritten) == 0
	}
	limit := len(original)+len(rewritten) > maxPendingSSE-len(queued.original)-len(queued.rewritten)
	if delivery.aborted || waiting && (oversized || limit) {
		if waiting && limit {
			delivery.stats.note("queue_limit")
		}
		if !oversized {
			delivery.interrupt()
		}
		tail := original
		if delivery.aborted && !oversized && !delivery.assembled {
			// Snapshots and other independent fields can still be restored
			// after releasing the original deltas.
			tail = rewritten
		} else {
			*delivery.restored = false
		}
		out := append(queued.original, tail...)
		return out, len(out) == 0
	}
	if waiting {
		s.queued = sseQueuedOutput{
			original:  append(queued.original, original...),
			rewritten: append(queued.rewritten, rewritten...),
			restored:  queued.restored || *delivery.restored,
		}
		return nil, true
	}

	*delivery.restored = queued.restored || *delivery.restored
	out := append(queued.rewritten, rewritten...)
	return out, len(out) == 0
}
