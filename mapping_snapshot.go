package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"time"
)

var (
	errMappingFileChanged = errors.New("the mapping directory changed; reload it before making changes")
	errMappingFileExists  = errors.New("a file with that name already exists")
	errMappingFileMissing = errors.New("the selected mapping file no longer exists")
)

// Directory availability and revisions are protected by configFileMu.
type mappingDirectoryState struct {
	registered bool
	present    bool
	loadedAt   int64
	digest     [sha256.Size]byte
	counts     mappingCounts
}

type mappingCounts struct {
	Total     int `json:"total"`
	Effective int `json:"effective"`
	Shadowed  int `json:"shadowed"`
}

type mappingLoadStatus struct {
	Version  string         `json:"version"`
	LoadedAt int64          `json:"loaded_at"`
	InSync   bool           `json:"in_sync"`
	Active   mappingCounts  `json:"active"`
	Disk     *mappingCounts `json:"disk,omitempty"`
	Invalid  bool           `json:"invalid,omitempty"`
}

// The editor revision also changes on inode replacement. For load status only
// compare bytes, names and actual priority, including shadowed definitions.
func (snapshot mappingEditorSnapshot) digest() [sha256.Size]byte {
	hash := sha256.New()
	for _, name := range snapshot.priority {
		version := snapshot.versions[name]
		io.WriteString(hash, name)
		hash.Write([]byte{0})
		hash.Write(version.Digest[:])
	}
	var digest [sha256.Size]byte
	hash.Sum(digest[:0])
	return digest
}

func (snapshot mappingEditorSnapshot) recordLoad(counts mappingCounts) {
	state.mappingDir = mappingDirectoryState{registered: true, present: snapshot.dirInfo != nil, loadedAt: time.Now().UnixMilli(), digest: snapshot.digest(), counts: counts}
}

func (snapshot mappingEditorSnapshot) loadStatus(list bool) mappingLoadStatus {
	loaded := state.mappingDir
	status := mappingLoadStatus{Version: pluginVersion, LoadedAt: loaded.loadedAt, Active: loaded.counts,
		InSync: loaded.registered && loaded.digest == snapshot.digest()}
	if status.InSync {
		status.Disk = &status.Active
	} else if !list {
		_, _, counts, err := snapshot.mergeDisk()
		if err == nil {
			status.Disk = &counts
		} else {
			status.Invalid = true
		}
	}
	return status
}

var mappingRevision struct {
	cfg          *compiledConfig
	dirInfo      os.FileInfo
	versions     map[string]mappingFileVersion
	orderVersion mappingFileVersion
	token        string
}

func mappingDirectoryMissing(dir string) error {
	mappingRevision.token = ""
	return fmt.Errorf("mapping directory %q is missing: %w", dir, os.ErrNotExist)
}

// A read can observe an error after opening a directory that was just moved.
func mappingDirectoryGone(dir string, err error) bool {
	if err == nil {
		return false
	}
	_, statErr := os.Stat(dir)
	return errors.Is(statErr, os.ErrNotExist)
}

type mappingFileStamp struct {
	ID     string
	Digest [sha256.Size]byte
}

type mappingFileVersion struct {
	info os.FileInfo
	mappingFileStamp
}

type mappingEditorSnapshot struct {
	dir          string
	dirInfo      os.FileInfo
	versions     map[string]mappingFileVersion
	priority     []string
	orderVersion mappingFileVersion
	pending      *pendingMappingChange
}

func sameMappingFile(a, b os.FileInfo) bool {
	return sameMappingDirectory(a, b) && (a == nil || a.Size() == b.Size() && a.ModTime().Equal(b.ModTime()))
}

func sameMappingDirectory(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return os.SameFile(a, b)
}

func sameMappingVersion(a, b mappingFileVersion) bool {
	return a.mappingFileStamp == b.mappingFileStamp && sameMappingFile(a.info, b.info)
}

func (snapshot mappingEditorSnapshot) revision(cfg *compiledConfig) string {
	if mappingRevision.token == "" || mappingRevision.cfg != cfg || !sameMappingDirectory(mappingRevision.dirInfo, snapshot.dirInfo) ||
		!sameMappingVersion(mappingRevision.orderVersion, snapshot.orderVersion) ||
		!maps.EqualFunc(mappingRevision.versions, snapshot.versions, sameMappingVersion) {
		mappingRevision.cfg = cfg
		mappingRevision.dirInfo = snapshot.dirInfo
		mappingRevision.versions = snapshot.versions
		mappingRevision.orderVersion = snapshot.orderVersion
		mappingRevision.token = rand.Text()
	}
	return mappingRevision.token
}

// Consume and hash the same file handle, then verify that it still names the
// version read. Metadata-only callers stream the bytes directly into the hash.
func readMappingVersion(path string, consume func(io.Reader) error) (mappingFileVersion, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return mappingFileVersion{}, err
	}
	if !before.Mode().IsRegular() {
		return mappingFileVersion{}, fmt.Errorf("%q must be a regular file", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return mappingFileVersion{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return mappingFileVersion{}, err
	}
	if !sameMappingFile(before, info) {
		return mappingFileVersion{}, errMappingFileChanged
	}
	id, err := mappingFileID(file, info)
	if err != nil {
		return mappingFileVersion{}, err
	}
	hash := sha256.New()
	reader := io.TeeReader(file, hash)
	if consume != nil {
		if err := consume(reader); err != nil {
			return mappingFileVersion{}, err
		}
	}
	size, err := io.Copy(io.Discard, reader)
	if err != nil {
		return mappingFileVersion{}, err
	}
	after, err := os.Lstat(path)
	if err != nil || !sameMappingFile(info, after) || (consume == nil && size != info.Size()) {
		return mappingFileVersion{}, errMappingFileChanged
	}
	return mappingFileVersion{info: info, mappingFileStamp: mappingFileStamp{ID: id, Digest: [sha256.Size]byte(hash.Sum(nil))}}, nil
}

func readSmallMappingFile(path string) ([]byte, mappingFileVersion, error) {
	var data []byte
	version, err := readMappingVersion(path, func(reader io.Reader) error {
		var err error
		data, err = io.ReadAll(io.LimitReader(reader, maxMappingFileSize+1))
		if len(data) > maxMappingFileSize {
			return fmt.Errorf("%q exceeds %d bytes", path, maxMappingFileSize)
		}
		return err
	})
	return data, version, err
}

func readMappingJSON(path string, value any) (mappingFileVersion, error) {
	return readMappingVersion(path, func(reader io.Reader) error {
		decoder := json.NewDecoder(reader)
		if err := decoder.Decode(value); err != nil {
			return err
		}
		var trailing json.RawMessage
		if err := decoder.Decode(&trailing); err != io.EOF {
			if err != nil {
				return err
			}
			return errors.New("expected a single JSON value")
		}
		return nil
	})
}

func readMappingEditorSnapshot(dir string, lock *mappingDirectoryLock) (mappingEditorSnapshot, error) {
	snapshot := mappingEditorSnapshot{dir: dir}
	if lock == nil {
		return snapshot, nil
	}
	snapshot.dirInfo = lock.info
	var err error
	snapshot.pending, err = recoverMappingChange(dir)
	if err != nil {
		return snapshot, err
	}
	names, err := listMappingFiles(dir)
	if err != nil {
		return snapshot, err
	}
	priority, orderVersion, err := readMappingOrder(dir)
	if err != nil {
		return snapshot, err
	}
	snapshot.priority = orderedMappingFiles(names, priority)
	snapshot.orderVersion = orderVersion
	snapshot.versions = make(map[string]mappingFileVersion, len(names))
	var total int64
	for _, name := range names {
		path := filepath.Join(dir, name)
		version, err := readMappingVersion(path, nil)
		if err != nil {
			return snapshot, fmt.Errorf("read mapping file %q: %w", path, err)
		}
		total += version.info.Size()
		if total > maxTotalMappingBytes {
			return snapshot, fmt.Errorf("config_path directory %q holds more than %d bytes of mappings", dir, maxTotalMappingBytes)
		}
		snapshot.versions[name] = version
	}
	err = snapshot.checkUnchanged()
	if err == nil {
		cleanupMappingDebris(dir)
	}
	return snapshot, err
}

func (snapshot mappingEditorSnapshot) totalBytes() int64 {
	var total int64
	for _, version := range snapshot.versions {
		total += version.info.Size()
	}
	return total
}

func (snapshot mappingEditorSnapshot) checkUnchanged() error {
	info, err := os.Stat(snapshot.dir)
	if errors.Is(err, os.ErrNotExist) && snapshot.dirInfo == nil {
		return nil
	}
	if err != nil || !sameMappingDirectory(snapshot.dirInfo, info) {
		return errMappingFileChanged
	}
	orderInfo, err := mappingFileInfo(filepath.Join(snapshot.dir, mappingOrderFilename))
	if err != nil || !sameMappingFile(snapshot.orderVersion.info, orderInfo) {
		return errMappingFileChanged
	}
	names, err := listMappingFiles(snapshot.dir)
	if err != nil || len(names) != len(snapshot.versions) {
		return errMappingFileChanged
	}
	for _, name := range names {
		current, err := os.Lstat(filepath.Join(snapshot.dir, name))
		if err != nil || !sameMappingFile(snapshot.versions[name].info, current) {
			return errMappingFileChanged
		}
	}
	return nil
}

func (snapshot mappingEditorSnapshot) merge(order []string, replaced, original string, content []byte) ([]replacementRule, map[string]string, error) {
	return snapshot.mergeCounting(order, replaced, original, content, nil)
}

func (snapshot mappingEditorSnapshot) mergeDisk() ([]replacementRule, map[string]string, mappingCounts, error) {
	var counts mappingCounts
	rules, sources, err := snapshot.mergeCounting(snapshot.priority, "", "", nil, &counts)
	counts.Effective = len(rules)
	counts.Shadowed = counts.Total - counts.Effective
	return rules, sources, counts, err
}

func (snapshot mappingEditorSnapshot) mergeCounting(order []string, replaced, original string, content []byte, counts *mappingCounts) ([]replacementRule, map[string]string, error) {
	return mergeMappingFilesWithSources(snapshot.dir, order, func(name string) ([]replacementRule, error) {
		if name == replaced {
			if content != nil {
				rules, err := parseMappingFile(bytes.NewReader(content))
				if err != nil {
					err = fmt.Errorf("parse mapping file: %w", err)
				}
				return rules, err
			}
			name = original
		}
		var rules []replacementRule
		version, err := readMappingVersion(filepath.Join(snapshot.dir, name), func(reader io.Reader) error {
			var err error
			rules, err = parseMappingFile(reader)
			if err != nil {
				return fmt.Errorf("parse mapping file: %w", err)
			}
			return nil
		})
		if err == nil && !sameMappingVersion(snapshot.versions[name], version) {
			err = errMappingFileChanged
		}
		if counts != nil {
			counts.Total += len(rules)
		}
		return rules, err
	})
}

func (snapshot mappingEditorSnapshot) publish(cfg *compiledConfig) (*compiledConfig, error) {
	if snapshot.dirInfo == nil && state.mappingDir.present {
		return cfg, mappingDirectoryMissing(snapshot.dir)
	}
	mappings, sources, counts, err := snapshot.mergeDisk()
	if err != nil {
		return cfg, err
	}
	compiled, err := cfg.withMappings(mappings, sources)
	if err != nil {
		return cfg, err
	}
	if err := snapshot.checkUnchanged(); err != nil {
		return cfg, err
	}
	publishConfig(&compiled)
	snapshot.recordLoad(counts)
	if err := snapshot.finishRecovery(); err != nil {
		return state.config.Load(), err
	}
	return state.config.Load(), nil
}

func (snapshot mappingEditorSnapshot) finishRecovery() error {
	if snapshot.pending == nil {
		return nil
	}
	mappingRevision.token = ""
	return snapshot.pending.cleanup(snapshot.dir)
}

func currentMappingEditorSnapshot(cfg *compiledConfig, lock *mappingDirectoryLock) (mappingEditorSnapshot, *compiledConfig, error) {
	snapshot, err := readMappingEditorSnapshot(cfg.configPath, lock)
	if snapshot.dirInfo != nil && err == nil {
		state.mappingDir.present = true
	}
	if state.mappingDir.present && (snapshot.dirInfo == nil && err == nil || mappingDirectoryGone(cfg.configPath, err)) {
		err = mappingDirectoryMissing(cfg.configPath)
	}
	if err == nil && snapshot.pending != nil {
		cfg, err = snapshot.publish(cfg)
		if err == nil {
			snapshot.pending = nil
		}
	}
	return snapshot, cfg, err
}

func readMappingConfigDocument(name string, list bool) (mappingConfigDocument, error) {
	configFileMu.Lock()
	defer configFileMu.Unlock()

	cfg := state.config.Load()
	lock, err := lockMappingDirectory(cfg.configPath)
	if err != nil {
		if state.mappingDir.present && errors.Is(err, os.ErrNotExist) {
			err = mappingDirectoryMissing(cfg.configPath)
		}
		return mappingConfigDocument{}, err
	}
	defer lock.close()
	snapshot, cfg, err := currentMappingEditorSnapshot(cfg, lock)
	if err != nil {
		return mappingConfigDocument{}, err
	}
	return snapshot.document(cfg, name, list)
}

func (snapshot mappingEditorSnapshot) document(cfg *compiledConfig, selected string, list bool) (mappingConfigDocument, error) {
	doc := mappingConfigDocument{
		ConfigPath: snapshot.dir, File: selected, Files: snapshot.priority, Revision: snapshot.revision(cfg),
		Status: snapshot.loadStatus(list),
	}
	if doc.Files == nil {
		doc.Files = []string{}
	}
	if list {
		doc.File = ""
		return doc, nil
	}
	if selected == "" {
		doc.Warnings, doc.WarningCount, doc.WarningsTruncated = warningsForCompiled(cfg)
		content := mergedMappingPreview(cfg)
		if len(*content) > maxMappingFileSize {
			// The panel cannot render this; report it instead of shipping a
			// multi-megabyte body through the management API.
			doc.Truncated = true
			return doc, nil
		}
		doc.Content = content
		return doc, nil
	}
	version, exists := snapshot.versions[selected]
	if !exists {
		return mappingConfigDocument{}, errMappingFileMissing
	}
	doc.Size = version.info.Size()
	if doc.Size <= maxMappingFileSize {
		content, readVersion, err := readSmallMappingFile(filepath.Join(snapshot.dir, selected))
		if err != nil {
			return mappingConfigDocument{}, err
		}
		if !sameMappingVersion(version, readVersion) {
			return mappingConfigDocument{}, errMappingFileChanged
		}
		doc.Editable = true
		value := string(content)
		doc.Content = &value
		if rules, errParse := parseMappingFile(bytes.NewReader(content)); errParse == nil {
			doc.Warnings, doc.WarningCount, doc.WarningsTruncated = warningsForReplacements(rules, selected)
		}
	}
	return doc, nil
}

func mergedMappingPreview(cfg *compiledConfig) *string {
	mappings := make(map[string]string)
	if cfg.rules != nil {
		for _, rule := range cfg.rules.rules {
			mappings[rule.request] = rule.upstream
		}
	}
	content, _ := json.MarshalIndent(mappings, "", "  ")
	value := string(content)
	return &value
}
