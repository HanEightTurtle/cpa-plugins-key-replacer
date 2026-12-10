package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

const (
	mappingPendingFilename = ".order.pending"
	mappingStagePrefix     = ".keyword-replacer-txn-"
	mappingTmpPrefix       = ".keyword-replacer.tmp-"
	mappingRejectedSuffix  = ".rejected"
)

// The journal is published before any visible file move. Its stamps
// distinguish a committed move from a new file that happens to reuse a name.
type pendingMappingChange struct {
	Stage       string
	Action      string
	File        string
	NewName     string
	Order       []string
	Mapping     mappingFileStamp
	OrderBefore mappingFileStamp

	journal mappingFileVersion
	applied bool
}

func createMappingDirectory(dir string) (*mappingDirectoryLock, error) {
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return nil, err
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, errMappingFileChanged
		}
		return nil, err
	}
	// Best effort: not every filesystem supports directory fsync.
	_ = syncMappingDirectory(filepath.Dir(dir))
	state.mappingDir.present = true
	lock, err := lockMappingDirectory(dir)
	if err == nil && lock == nil {
		return nil, mappingDirectoryMissing(dir)
	}
	return lock, err
}

func (snapshot mappingEditorSnapshot) commit(change mappingChange, content []byte, priority []string) error {
	target := ""
	switch change.Action {
	case "create":
		target = change.File
	case "rename":
		target = change.NewName
	}
	if target != "" {
		if err := requireMissingMappingPath(filepath.Join(snapshot.dir, target)); err != nil {
			return err
		}
	}
	if err := snapshot.checkUnchanged(); err != nil {
		return err
	}

	if snapshot.dirInfo == nil {
		return nil // The only operation here is reordering an empty list.
	}

	switch change.Action {
	case "update":
		version := snapshot.versions[change.File]
		path := filepath.Join(snapshot.dir, change.File)
		return replaceMappingFile(path, content, version.info.Mode().Perm(), false, func() error {
			if err := checkMappingVersion(path, version); err != nil {
				return err
			}
			return snapshot.checkUnchanged()
		})
	case "reorder":
		if slices.Equal(snapshot.priority, priority) {
			return nil
		}
		return writeMappingOrder(snapshot.dir, priority, snapshot.orderVersion)
	}

	pending, err := snapshot.prepareChange(change, content, priority)
	if err != nil {
		return err
	}
	return pending.apply(snapshot)
}

func (pending pendingMappingChange) apply(snapshot mappingEditorSnapshot) error {
	stage := filepath.Join(snapshot.dir, pending.Stage)
	staged := filepath.Join(stage, "mapping")
	source := filepath.Join(snapshot.dir, pending.File)

	if pending.Action != "create" {
		if err := checkMappingVersion(source, snapshot.versions[pending.File]); err != nil {
			return errors.Join(err, pending.cleanup(snapshot.dir))
		}
		if err := moveMappingNoReplace(source, staged); err != nil {
			return errors.Join(err, pending.cleanup(snapshot.dir))
		}
		if err := syncMappingDirectory(snapshot.dir); err != nil {
			return err
		}
		if err := syncMappingDirectory(stage); err != nil {
			return err
		}
		if err := checkMappingStamp(staged, pending.Mapping); err != nil {
			return errors.Join(err, pending.rollbackFile(snapshot.dir, staged))
		}
	}
	if pending.Action == "delete" {
		return nil
	}

	target := source
	if pending.Action == "rename" {
		target = filepath.Join(snapshot.dir, pending.NewName)
	}
	if err := moveMappingNoReplace(staged, target); err != nil {
		if existing, _ := mappingFileInfo(target); errors.Is(err, os.ErrExist) || existing != nil {
			err = errMappingFileExists
		}
		return errors.Join(err, pending.rollbackFile(snapshot.dir, staged))
	}
	return errors.Join(syncMappingDirectory(snapshot.dir), syncMappingDirectory(stage))
}

func (snapshot mappingEditorSnapshot) prepareChange(change mappingChange, content []byte, priority []string) (*pendingMappingChange, error) {
	stage, err := os.MkdirTemp(snapshot.dir, mappingStagePrefix)
	if err != nil {
		return nil, err
	}
	journaled := false
	defer func() {
		if !journaled {
			_ = os.RemoveAll(stage)
		}
	}()

	pending := &pendingMappingChange{
		Stage: filepath.Base(stage), Action: change.Action, File: change.File,
		NewName: change.NewName, Order: priority, OrderBefore: snapshot.orderVersion.mappingFileStamp,
		Mapping: snapshot.versions[change.File].mappingFileStamp,
	}
	if change.Action == "create" {
		staged := filepath.Join(stage, "mapping")
		if err := writeMappingStageFile(staged, content); err != nil {
			return nil, err
		}
		version, err := readMappingVersion(staged, nil)
		if err != nil {
			return nil, err
		}
		pending.Mapping = version.mappingFileStamp
	}
	if err := snapshot.checkUnchanged(); err != nil {
		target := change.NewName
		if change.Action == "create" {
			target = change.File
		}
		if target != "" {
			if collision := requireMissingMappingPath(filepath.Join(snapshot.dir, target)); collision != nil {
				return nil, collision
			}
		}
		return nil, err
	}
	metadata, err := json.Marshal(pending)
	if err != nil {
		return nil, err
	}
	journal := filepath.Join(stage, "journal")
	if err := writeMappingStageFile(journal, metadata); err != nil {
		return nil, err
	}
	if err := syncMappingDirectory(stage); err != nil {
		return nil, err
	}
	path := filepath.Join(snapshot.dir, mappingPendingFilename)
	if err := moveMappingNoReplace(journal, path); err != nil {
		return nil, err
	}
	journaled = true
	pending.journal, err = readMappingVersion(path, nil)
	if err != nil {
		return nil, err
	}
	return pending, errors.Join(syncMappingDirectory(snapshot.dir), syncMappingDirectory(stage))
}

func recoverMappingChange(dir string) (*pendingMappingChange, error) {
	journal := filepath.Join(dir, mappingPendingFilename)
	var pending pendingMappingChange
	version, err := readMappingJSON(journal, &pending)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, quarantineMappingJournal(dir, fmt.Errorf("read %s: %w", journal, err))
	}
	if !strings.HasPrefix(pending.Stage, mappingStagePrefix) || filepath.Base(pending.Stage) != pending.Stage ||
		!validMappingFilename(pending.File) || (pending.Action == "rename" && !validMappingFilename(pending.NewName)) ||
		(pending.Action != "rename" && pending.Action != "create" && pending.Action != "delete") ||
		pending.Mapping.ID == "" {
		return nil, quarantineMappingJournal(dir, fmt.Errorf("invalid mapping transaction %q", journal))
	}
	stage := filepath.Join(dir, pending.Stage)
	stageInfo, err := os.Lstat(stage)
	if err != nil || !stageInfo.IsDir() {
		return nil, quarantineMappingJournal(dir, fmt.Errorf("mapping transaction staging directory %q is unavailable", stage))
	}

	pending.journal = version
	pending.applied, err = pending.recoverFile(dir, stage)
	if err != nil {
		return nil, err
	}
	if pending.applied {
		err = pending.recoverOrder(dir, stage)
	} else {
		err = pending.restoreOrder(dir, stage)
	}
	return &pending, err
}

func (pending pendingMappingChange) recoverFile(dir, stage string) (bool, error) {
	staged := filepath.Join(stage, "mapping")
	held, err := mappingFileInfo(staged)
	if err != nil {
		return false, err
	}
	switch pending.Action {
	case "create":
		if held != nil {
			return false, nil
		}
		return movedMappingMatches(filepath.Join(dir, pending.File), pending.Mapping)
	case "rename":
		if held != nil {
			return pending.recoverStagedRename(dir, staged)
		}
		return movedMappingMatches(filepath.Join(dir, pending.NewName), pending.Mapping)
	case "delete":
		if held == nil {
			return false, nil
		}
		if err := checkMappingStamp(staged, pending.Mapping); err != nil {
			return false, restoreMappingFile(staged, filepath.Join(dir, pending.File))
		}
		return true, nil
	}
	return false, fmt.Errorf("invalid mapping action %q", pending.Action)
}

func (pending pendingMappingChange) recoverStagedRename(dir, staged string) (bool, error) {
	source := filepath.Join(dir, pending.File)
	restoreErr := restoreMappingFile(staged, source)
	if restoreErr == nil {
		return false, nil
	}
	existing, err := mappingFileInfo(source)
	if err != nil || existing == nil {
		return false, errors.Join(restoreErr, err)
	}
	// An external writer reused the old name. Complete the planned rename
	// only if the staged file is ours and the new name is still available.
	matches, err := movedMappingMatches(staged, pending.Mapping)
	if err != nil || !matches {
		return false, errors.Join(restoreErr, err)
	}
	target := filepath.Join(dir, pending.NewName)
	if err := moveMappingNoReplace(staged, target); err != nil {
		return false, errors.Join(restoreErr, fmt.Errorf("complete rename to %q: %w", target, err))
	}
	return true, errors.Join(syncMappingDirectory(dir), syncMappingDirectory(filepath.Dir(staged)))
}

// With stable IDs a recreated name belongs to an external writer even when
// its bytes match. FAT recovery additionally requires the staged digest.
func movedMappingMatches(path string, stamp mappingFileStamp) (bool, error) {
	info, err := mappingFileInfo(path)
	if err != nil || info == nil || !info.Mode().IsRegular() {
		return false, err
	}
	version, err := readMappingVersion(path, nil)
	sameID := version.ID == stamp.ID
	if strings.HasPrefix(stamp.ID, "content:") {
		sameID = version.mappingFileStamp == stamp
	}
	return err == nil && sameID, err
}

func (pending pendingMappingChange) rollbackFile(dir, staged string) error {
	if pending.Action != "create" {
		if err := restoreMappingFile(staged, filepath.Join(dir, pending.File)); err != nil {
			return err
		}
	}
	return pending.cleanup(dir)
}

func restoreMappingFile(staged, target string) error {
	if err := moveMappingNoReplace(staged, target); err != nil {
		return fmt.Errorf("restore %q from %q: %w", target, staged, err)
	}
	return errors.Join(syncMappingDirectory(filepath.Dir(target)), syncMappingDirectory(filepath.Dir(staged)))
}

func (pending pendingMappingChange) restoreOrder(dir, stage string) error {
	previous := filepath.Join(stage, "order-previous")
	held, err := mappingFileInfo(previous)
	if err != nil || held == nil {
		return err
	}
	path := filepath.Join(dir, mappingOrderFilename)
	current, err := mappingFileInfo(path)
	if err != nil {
		return err
	}
	// If order was already installed, preserve it or the external order
	// that superseded it. An unexpected captured order must be kept.
	if current != nil && checkMappingStamp(previous, pending.OrderBefore) == nil {
		return nil
	}
	return restoreMappingFile(previous, path)
}

func (pending pendingMappingChange) recoverOrder(dir, stage string) error {
	path := filepath.Join(dir, mappingOrderFilename)
	previous := filepath.Join(stage, "order-previous")
	held, err := mappingFileInfo(previous)
	if err != nil {
		return err
	}
	currentOrder, current, err := readMappingOrder(dir)
	if err != nil {
		return err
	}
	if held != nil {
		if err := checkMappingStamp(previous, pending.OrderBefore); err != nil {
			return restoreMappingFile(previous, path)
		}
		if current.info != nil {
			return nil // Previously installed or externally written.
		}
	} else if current.mappingFileStamp != pending.OrderBefore {
		return nil // Respect an external order edit, replacement, or removal.
	}

	names, err := listMappingFiles(dir)
	if err != nil {
		return err
	}
	final := orderedMappingFiles(names, pending.Order)
	if current.info != nil {
		if slices.Equal(final, currentOrder) {
			return nil
		}
		if err := moveMappingNoReplace(path, previous); err != nil {
			return err
		}
		if err := errors.Join(syncMappingDirectory(dir), syncMappingDirectory(stage)); err != nil {
			return err
		}
		if err := checkMappingStamp(previous, pending.OrderBefore); err != nil {
			return restoreMappingFile(previous, path)
		}
	}
	// Installation cannot overwrite an order created after the capture.
	err = writeMappingOrder(dir, final, mappingFileVersion{})
	if errors.Is(err, errMappingFileChanged) {
		return nil
	}
	return err
}

func (pending pendingMappingChange) cleanup(dir string) error {
	journal := filepath.Join(dir, mappingPendingFilename)
	if err := checkMappingVersion(journal, pending.journal); err != nil {
		return err
	}
	if err := os.Remove(journal); err != nil {
		return err
	}
	if err := syncMappingDirectory(dir); err != nil {
		return err
	}
	if err := os.RemoveAll(filepath.Join(dir, pending.Stage)); err != nil {
		return err
	}
	// Best effort: not every filesystem supports directory fsync.
	_ = syncMappingDirectory(dir)
	return nil
}

// quarantineMappingJournal keeps the directory loadable when a journal cannot
// be interpreted. Refusing to load only hides the real state: the plugin would
// keep running old mappings while every management call fails. Files still held
// by a staging directory are salvaged under a fresh name first. It returns nil
// once the journal has been moved aside, so the caller can load the directory.
func quarantineMappingJournal(dir string, reason error) error {
	if err := salvageMappingStages(dir); err != nil {
		return errors.Join(reason, err)
	}
	journal := filepath.Join(dir, mappingPendingFilename)
	target := journal + mappingRejectedSuffix
	for attempt := 1; attempt <= 16; attempt++ {
		info, err := mappingFileInfo(target)
		if err != nil {
			return errors.Join(reason, err)
		}
		if info == nil {
			break
		}
		target = fmt.Sprintf("%s%s-%d", journal, mappingRejectedSuffix, attempt)
	}
	if err := moveMappingNoReplace(journal, target); err != nil {
		return errors.Join(reason, err)
	}
	// Best effort: not every filesystem supports directory fsync.
	_ = syncMappingDirectory(dir)
	return nil
}

// salvageMappingStages returns any file stranded inside a staging directory to
// the mapping directory under a name the loader accepts.
func salvageMappingStages(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), mappingStagePrefix) {
			continue
		}
		staged := filepath.Join(dir, entry.Name(), "mapping")
		info, err := mappingFileInfo(staged)
		if err != nil {
			return err
		}
		if info == nil || !info.Mode().IsRegular() {
			continue
		}
		target, err := freeRecoveredMappingName(dir)
		if err != nil {
			return err
		}
		if err := moveMappingNoReplace(staged, target); err != nil {
			return err
		}
		// Best effort: not every filesystem supports directory fsync.
		_ = syncMappingDirectory(dir)
	}
	return nil
}

func freeRecoveredMappingName(dir string) (string, error) {
	for index := 1; index <= 1000; index++ {
		name := filepath.Join(dir, fmt.Sprintf("recovered-%d.json", index))
		info, err := mappingFileInfo(name)
		if err != nil {
			return "", err
		}
		if info == nil {
			return name, nil
		}
	}
	return "", fmt.Errorf("no free name for a salvaged mapping in %q", dir)
}

// cleanupMappingDebris removes staging directories and temporary files that no
// journal references any more. Only aged debris is touched so a concurrent
// writer's fresh files stay intact.
func cleanupMappingDebris(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-time.Hour)
	for _, entry := range entries {
		name := entry.Name()
		regular := entry.Type().IsRegular() && strings.HasPrefix(name, mappingTmpPrefix)
		staged := entry.IsDir() && strings.HasPrefix(name, mappingStagePrefix)
		if !regular && !staged {
			continue
		}
		info, err := entry.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		_ = os.RemoveAll(filepath.Join(dir, name))
	}
}

func mappingFileInfo(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return info, err
}

func requireMissingMappingPath(path string) error {
	info, err := mappingFileInfo(path)
	if info != nil {
		return errMappingFileExists
	}
	return err
}

func checkMappingStamp(path string, expected mappingFileStamp) error {
	actual, err := readMappingVersion(path, nil)
	if err != nil {
		return err
	}
	if actual.mappingFileStamp != expected {
		return errMappingFileChanged
	}
	return nil
}

func checkMappingVersion(path string, expected mappingFileVersion) error {
	actual, err := readMappingVersion(path, nil)
	if errors.Is(err, os.ErrNotExist) && expected.info == nil {
		return nil
	}
	if err != nil || !sameMappingVersion(expected, actual) {
		return errMappingFileChanged
	}
	return nil
}

func writeMappingOrder(dir string, order []string, expected mappingFileVersion) error {
	if order == nil {
		order = []string{}
	}
	content, _ := json.Marshal(order)
	content = append(content, '\n')
	path := filepath.Join(dir, mappingOrderFilename)
	return replaceMappingFile(path, content, 0o600, expected.info == nil, func() error {
		return checkMappingVersion(path, expected)
	})
}

func replaceMappingFile(path string, content []byte, mode os.FileMode, create bool, check func() error) error {
	dir := filepath.Dir(path)
	temporary, err := os.CreateTemp(dir, mappingTmpPrefix+"*")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	if err := writeAndCloseMappingFile(temporary, content, mode); err != nil {
		return err
	}
	if err := check(); err != nil {
		return err
	}
	if create {
		err = moveMappingNoReplace(temporary.Name(), path)
		if errors.Is(err, os.ErrExist) {
			return errMappingFileChanged
		}
	} else {
		err = os.Rename(temporary.Name(), path)
	}
	if err != nil {
		return err
	}
	return syncMappingDirectory(dir)
}

func writeMappingStageFile(path string, content []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	return writeAndCloseMappingFile(file, content, 0o600)
}

func writeAndCloseMappingFile(file *os.File, content []byte, mode os.FileMode) error {
	defer file.Close()
	if err := file.Chmod(mode); err != nil {
		return err
	}
	if _, err := file.Write(content); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	return file.Close()
}

func syncMappingDirectory(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	file, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer file.Close()
	return file.Sync()
}
