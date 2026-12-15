package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	usageFilename = ".keyword-replacer.stats"
	usageInterval = 30 * time.Second
	maxUsageBytes = 32 << 20
)

type usageArchive struct {
	Version int       `json:"version"`
	Epoch   string    `json:"epoch"`
	SavedAt int64     `json:"saved_at"`
	Data    usageData `json:"data"`
}

// The request path only updates in-memory counts. File I/O is serialized
// separately and never holds the stats mutex during a read, write or fsync.
type usageStorage struct {
	ioMu    sync.Mutex
	dir     string
	epoch   string
	savedAt int64
	failed  bool
	retired bool
	timer   *time.Timer
	pending *usageData
}

func (s *usageStats) statusLocked() string {
	switch {
	case s.dir == "":
		return "memory"
	case s.failed:
		return "error"
	case s.pending != nil:
		return "pending"
	default:
		return "ready"
	}
}

func (s *usageStats) targetsLocked() []*usageData {
	if s.dir == "" || s.retired {
		return []*usageData{&s.data}
	}
	if s.pending == nil {
		data := newUsageData()
		s.pending = &data
	}
	if s.timer == nil {
		s.timer = time.AfterFunc(usageInterval, func() { s.flush() })
	}
	return []*usageData{&s.data, s.pending}
}

// Called while the directory lock is held on the first successful configure.
// Unreadable statistics must never prevent mapping publication.
func (s *usageStats) attach(dir string) {
	s.mu.Lock()
	if s.dir != "" {
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	archive, err := readUsageArchive(dir)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dir = dir
	s.failed = err != nil
	if err == nil {
		s.data = archive.Data
		s.epoch = archive.Epoch
		s.savedAt = archive.SavedAt
	}
}

var errUsageArchive = errors.New("invalid statistics archive")

func readUsageArchive(dir string) (usageArchive, error) {
	path := filepath.Join(dir, usageFilename)
	archive := usageArchive{Version: 1, Data: newUsageData()}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return archive, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxUsageBytes {
		return usageArchive{}, errUsageArchive
	}
	file, err := os.Open(path)
	if err != nil {
		return usageArchive{}, err
	}
	defer file.Close()
	current, err := file.Stat()
	if err != nil || !os.SameFile(info, current) {
		return usageArchive{}, errUsageArchive
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxUsageBytes+1))
	var stored usageArchive
	if err != nil || len(raw) > maxUsageBytes || json.Unmarshal(raw, &stored) != nil || stored.Version != 1 {
		return usageArchive{}, errUsageArchive
	}
	d := stored.Data
	if d.Models == nil || d.Protocols == nil || d.Fields == nil || d.Diagnostics == nil || d.Words == nil ||
		len(d.Models) > maxStatModels+1 || len(d.Protocols) > 32 || len(d.Fields) > 16 || len(d.Diagnostics) > 64 || len(d.Words) > maxMappings ||
		len(stored.Epoch) > 64 {
		return usageArchive{}, errUsageArchive
	}
	for _, values := range []map[string]uint64{d.Models, d.Protocols, d.Fields, d.Diagnostics} {
		for key := range values {
			if len(key) > 128 {
				return usageArchive{}, errUsageArchive
			}
		}
	}
	for key := range d.Words {
		if len(key) != 64 {
			return usageArchive{}, errUsageArchive
		}
		if _, err := hex.DecodeString(key); err != nil {
			return usageArchive{}, errUsageArchive
		}
	}
	return stored, nil
}

func (d *usageData) merge(delta *usageData) {
	if delta == nil {
		return
	}
	d.MaskOperations += delta.MaskOperations
	d.UnmaskOperations += delta.UnmaskOperations
	d.Hits += delta.Hits
	for key, n := range delta.Models {
		if _, ok := d.Models[key]; !ok && len(d.Models) >= maxStatModels {
			key = "(other)"
		}
		d.Models[key] += n
	}
	for key, n := range delta.Protocols {
		d.Protocols[key] += n
	}
	for key, n := range delta.Fields {
		d.Fields[key] += n
	}
	for key, n := range delta.Diagnostics {
		d.Diagnostics[key] += n
	}
	for key, counter := range delta.Words {
		d.addWord(key, counter)
	}
}

// Merge only this process's increments, never last-writer-wins snapshots.
// A reset rotates the epoch so a late writer cannot resurrect cleared totals.
func storeUsage(dir, epoch string, delta *usageData, reset bool) (usageArchive, error) {
	lock, err := lockMappingDirectory(dir)
	if err != nil {
		return usageArchive{}, err
	}
	if lock == nil {
		if reset {
			return usageArchive{Version: 1, Data: newUsageData()}, nil
		}
		return usageArchive{}, os.ErrNotExist
	}
	defer lock.close()
	archive := usageArchive{Version: 1, Data: newUsageData()}
	if reset {
		archive.Epoch = rand.Text()
	} else {
		archive, err = readUsageArchive(dir)
		if err != nil {
			return usageArchive{}, err
		}
		if archive.Epoch != epoch {
			return archive, nil
		}
		archive.Data.merge(delta)
	}
	archive.SavedAt = time.Now().UnixMilli()
	raw, err := json.Marshal(archive)
	if err != nil || len(raw) > maxUsageBytes {
		return usageArchive{}, errUsageArchive
	}
	path := filepath.Join(dir, usageFilename)
	check := func() error {
		current, err := os.Stat(dir)
		if err != nil || !os.SameFile(lock.info, current) {
			return errMappingFileChanged
		}
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) || err == nil && info.Mode().IsRegular() {
			return nil
		}
		return errUsageArchive
	}
	err = replaceMappingFile(path, raw, 0600, false, check)
	return archive, err
}

func (s *usageStats) flush() error { return s.persist(false, false) }
func (s *usageStats) reset() error { return s.persist(true, false) }

// retire stops the timer and persists the last delta after the plugin switches
// to another mapping directory. Later in-flight calls only touch memory.
func (s *usageStats) retire() error { return s.persist(false, true) }

var retiredUsage struct {
	sync.Mutex
	items []*usageStats
}

func (s *usageStats) retireForSwitch() {
	if err := s.retire(); err == nil {
		return
	}
	retiredUsage.Lock()
	retiredUsage.items = append(retiredUsage.items, s)
	retiredUsage.Unlock()
}

func flushRetiredUsage() {
	retiredUsage.Lock()
	items := retiredUsage.items
	retiredUsage.items = nil
	retiredUsage.Unlock()
	for _, s := range items {
		_ = s.flush()
	}
}

func (s *usageStats) persist(reset, retire bool) error {
	s.ioMu.Lock()
	defer s.ioMu.Unlock()
	s.mu.Lock()
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	if retire {
		s.retired = true
	}
	delta, dir, epoch := s.pending, s.dir, s.epoch
	if !reset && delta == nil {
		s.mu.Unlock()
		return nil
	}
	maskBase, unmaskBase := state.maskOperations.Load(), state.unmaskOperations.Load()
	recentCut := s.recentSeq
	s.pending = nil
	s.mu.Unlock()

	archive := usageArchive{Version: 1, Data: newUsageData()}
	var err error
	if dir != "" {
		archive, err = storeUsage(dir, epoch, delta, reset)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failed = err != nil
	if err != nil {
		if delta != nil {
			delta.merge(s.pending)
			s.pending = delta
		}
		return err
	}
	if reset || archive.Epoch != epoch {
		if reset {
			// Subtract the pre-reset baseline atomically so increments that
			// arrived while the archive was being written are not lost.
			state.maskOperations.Add(^maskBase + 1)
			state.unmaskOperations.Add(^unmaskBase + 1)
		}
		kept := s.recent[:0]
		for _, event := range s.recent {
			if event.seq > recentCut {
				kept = append(kept, event)
			}
		}
		s.recent = kept
	}
	s.data = archive.Data
	s.data.merge(s.pending)
	s.epoch = archive.Epoch
	s.savedAt = archive.SavedAt
	return nil
}
