package main

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxStatModels = 128
	maxRecentHits = 50
	termPageSize  = 100
)

type requestHits struct {
	words  map[string]uint64
	fields map[string]uint64
	total  uint64
}

// The word map also deduplicates rules for the per-turn reverse matcher.
func (h *requestHits) add(word, field string) bool {
	if h.words == nil {
		h.words = make(map[string]uint64)
		h.fields = make(map[string]uint64, 3)
	}
	h.words[word]++
	h.fields[field]++
	h.total++
	return h.words[word] == 1
}

type usageCounter struct {
	Hits uint64 `json:"hits"`
	Last int64  `json:"last"`
}

// Never retain a request ID, mapping value, or request/response body.
type recentHit struct {
	Time     int64             `json:"time"`
	Model    string            `json:"model"`
	Protocol string            `json:"protocol"`
	Hits     uint64            `json:"hits"`
	Fields   map[string]uint64 `json:"fields"`
	seq      uint64
}

type usageData struct {
	Diagnostics      map[string]uint64       `json:"diagnostics"`
	MaskOperations   uint64                  `json:"mask_operations"`
	UnmaskOperations uint64                  `json:"unmask_operations"`
	Hits             uint64                  `json:"hits"`
	Models           map[string]uint64       `json:"models"`
	Protocols        map[string]uint64       `json:"protocols"`
	Fields           map[string]uint64       `json:"fields"`
	Words            map[string]usageCounter `json:"words"`
}

type usageStats struct {
	mu        sync.Mutex
	data      usageData
	recent    []recentHit
	recentSeq uint64
	usageStorage
}

func newUsageData() usageData {
	return usageData{Diagnostics: map[string]uint64{}, Models: map[string]uint64{}, Protocols: map[string]uint64{}, Fields: map[string]uint64{}, Words: map[string]usageCounter{}}
}

func newUsageStats() *usageStats { return &usageStats{data: newUsageData()} }

func usageKey(file, word string) string {
	hash := sha256.Sum256([]byte(file + "\x00" + word))
	return hex.EncodeToString(hash[:])
}

func (s *usageStats) record(cfg *compiledConfig, format requestFormat, hits requestHits) {
	now := time.Now().UnixMilli()
	model := format.model
	if model == "" {
		model = format.requestedModel
	}
	if model == "" || len(model) > 128 {
		model = "(other)"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.data.Models[model]; !ok && len(s.data.Models) >= maxStatModels {
		model = "(other)"
	}
	s.recentSeq++
	event := recentHit{Time: now, Model: model, Protocol: format.protocol, Hits: hits.total, Fields: hits.fields, seq: s.recentSeq}
	state.maskOperations.Add(1)
	if len(s.recent) == maxRecentHits {
		copy(s.recent, s.recent[1:])
		s.recent = s.recent[:maxRecentHits-1]
	}
	s.recent = append(s.recent, event)
	targets := s.targetsLocked()
	for _, d := range targets {
		d.MaskOperations++
		d.Hits += hits.total
		d.Models[model] += hits.total
		d.Protocols[format.protocol] += hits.total
		for field, count := range hits.fields {
			d.Fields[field] += count
		}
	}
	for word, count := range hits.words {
		key := usageKey(cfg.mappingSources[word], word)
		for _, d := range targets {
			d.addWord(key, usageCounter{Hits: count, Last: now})
		}
	}
}

func (s *usageStats) recordRestore() {
	s.mu.Lock()
	state.unmaskOperations.Add(1)
	for _, d := range s.targetsLocked() {
		d.UnmaskOperations++
	}
	s.mu.Unlock()
}

func (s *usageStats) note(reason string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range s.targetsLocked() {
		d.Diagnostics[reason]++
	}
}

func (d *usageData) addWord(key string, value usageCounter) {
	counter, exists := d.Words[key]
	if !exists && len(d.Words) >= maxMappings {
		d.Diagnostics["term_limit"]++
		return
	}
	counter.Hits += value.Hits
	counter.Last = max(counter.Last, value.Last)
	d.Words[key] = counter
}

type statisticsDocument struct {
	TotalMaskOperations   uint64 `json:"total_mask_operations"`
	TotalUnmaskOperations uint64 `json:"total_unmask_operations"`
	Storage               string `json:"storage"`
	SavedAt               int64  `json:"saved_at"`
	MaskOperations        uint64 `json:"mask_operations"`
	UnmaskOperations      uint64 `json:"unmask_operations"`
	ActiveRequests        int    `json:"active_requests"`
	Capacity              int    `json:"capacity"`
	MappingCount          int    `json:"mapping_count"`
	Hits                  uint64 `json:"hits"`
}

func currentStatistics() statisticsDocument {
	cfg := state.config.Load()
	state.mu.RLock()
	active := len(state.active)
	state.mu.RUnlock()
	s := cfg.stats
	s.mu.Lock()
	defer s.mu.Unlock()
	return statisticsDocument{Storage: s.statusLocked(), SavedAt: s.savedAt, MaskOperations: state.maskOperations.Load(), UnmaskOperations: state.unmaskOperations.Load(),
		TotalMaskOperations: s.data.MaskOperations, TotalUnmaskOperations: s.data.UnmaskOperations,
		ActiveRequests: active, Capacity: maxActiveRequests, MappingCount: cfg.rules.size(), Hits: s.data.Hits}
}

type usageFile struct {
	File  string `json:"file"`
	Total int    `json:"total"`
	Used  int    `json:"used"`
	usageCounter
}

type usageTerm struct {
	Word string `json:"word"`
	usageCounter
}

type usageDetails struct {
	Recent      []recentHit       `json:"recent"`
	Diagnostics map[string]uint64 `json:"diagnostics"`
	Models      map[string]uint64 `json:"models"`
	Protocols   map[string]uint64 `json:"protocols"`
	Fields      map[string]uint64 `json:"fields"`
	Files       []usageFile       `json:"files"`
	Terms       []usageTerm       `json:"terms,omitempty"`
	Total       int               `json:"total"`
	Page        int               `json:"page"`
}

// Keep five-second polls constant time. Only an explicit drill-down resolves
// counters against the current, immutable set of mappings.
func (cfg *compiledConfig) usageDetails(query url.Values) usageDetails {
	page, _ := strconv.Atoi(query.Get("page"))
	page = min(max(1, page), maxMappings/termPageSize)
	file := query.Get("file")
	result := usageDetails{Page: page, Files: []usageFile{}}
	s := cfg.stats
	s.mu.Lock()
	result.Recent = slices.Clone(s.recent)
	slices.Reverse(result.Recent)
	result.Diagnostics = maps.Clone(s.data.Diagnostics)
	result.Models = maps.Clone(s.data.Models)
	result.Fields = maps.Clone(s.data.Fields)
	result.Protocols = maps.Clone(s.data.Protocols)
	// Use the same snapshot for every file and term, even during a reset.
	// Hashing the active dictionary happens outside the request-path lock.
	counts := maps.Clone(s.data.Words)
	s.mu.Unlock()
	if cfg.rules == nil {
		return result
	}
	files := make(map[string]*usageFile)
	for _, rule := range cfg.rules.rules {
		name := cfg.mappingSources[rule.request]
		summary := files[name]
		if summary == nil {
			summary = &usageFile{File: name}
			files[name] = summary
		}
		var count usageCounter
		if len(counts) > 0 {
			count = counts[usageKey(name, rule.request)]
		}
		summary.Total++
		if count.Hits > 0 {
			summary.Used++
		}
		summary.Hits += count.Hits
		summary.Last = max(summary.Last, count.Last)
		if file != "" && file == name {
			result.Total++
			if (result.Total-1)/termPageSize == page-1 {
				word := rule.request
				if len(word) > 512 {
					word = previewToken(word)
				}
				result.Terms = append(result.Terms, usageTerm{Word: strings.Clone(word), usageCounter: count})
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		result.Files = append(result.Files, *files[name])
	}
	return result
}
