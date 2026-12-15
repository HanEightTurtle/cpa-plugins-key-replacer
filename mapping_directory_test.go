package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

func loadReplacementMappings(configPath string) ([]replacementRule, error) {
	dir := mappingDirectory(configPath)
	lock, err := lockMappingDirectory(dir)
	if err != nil {
		return nil, err
	}
	defer lock.close()
	snapshot, err := readMappingEditorSnapshot(dir, lock)
	if err != nil {
		return nil, err
	}
	rules, _, err := snapshot.merge(snapshot.priority, "", "", nil)
	return rules, err
}

func writeMappingTestFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func requireMappingError(t *testing.T, response pluginapi.ManagementResponse, status int, code string) {
	t.Helper()
	var body managementErrorDocument
	if err := json.Unmarshal(response.Body, &body); response.StatusCode != status || err != nil || body.Error.Code != code {
		t.Fatalf("response = %d %s, want %d %s (%v)", response.StatusCode, response.Body, status, code, err)
	}
}

func TestMissingMappingDirectoryPreservesPublishedConfigAndInvalidatesRevision(t *testing.T) {
	for _, empty := range []bool{false, true} {
		t.Run(fmt.Sprintf("empty=%t", empty), func(t *testing.T) {
			setTestConfig(t, defaultPluginConfig())
			parent := t.TempDir()
			dir, moved := filepath.Join(parent, "current"), filepath.Join(parent, "moved")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if !empty {
				writeMappingTestFile(t, dir, "A.json", `{"alpha":"bravo"}`)
			}
			configureForTest(t, pluginConfig{ConfigPath: dir})
			before := getMapping(t)
			effective := state.config.Load()
			if err := os.Rename(dir, moved); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{dir, filepath.Join(parent, "new-missing")} {
				raw, err := yaml.Marshal(pluginConfig{ConfigPath: path})
				if err != nil {
					t.Fatal(err)
				}
				if err := configure(lifecycleRequest{SchemaVersion: rpcSchemaVersion, ConfigYAML: raw}); err == nil {
					t.Fatalf("reconfigured to missing directory %q", path)
				}
				if state.config.Load() != effective {
					t.Fatal("lost published config")
				}
			}

			change := mappingChange{Action: "create", File: "new.json", Revision: before.Revision}
			requireMappingError(t, callManagementMethod(t, http.MethodGet, managementMappingsPath, nil), 409, "config_unavailable")
			requireMappingError(t, postMappingChange(t, change), 409, "config_unavailable")
			if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("management recreated missing directory: %v", err)
			}
			if err := os.Rename(moved, dir); err != nil {
				t.Fatal(err)
			}
			configureForTest(t, pluginConfig{ConfigPath: dir})
			requireMappingError(t, postMappingChange(t, change), 409, "config_changed")
			if got := getMapping(t).Revision; got == before.Revision {
				t.Fatal("restored directory kept the pre-outage revision")
			}
			configureForTest(t, pluginConfig{ConfigPath: t.TempDir()})
			if count := currentStatistics().MappingCount; count != 0 {
				t.Fatalf("an existing empty directory published %d rules", count)
			}
		})
	}
}

func TestCreatedEmptyMappingDirectoryRemainsRequired(t *testing.T) {
	setTestConfig(t, defaultPluginConfig())
	dir := filepath.Join(t.TempDir(), "new")
	configureForTest(t, pluginConfig{ConfigPath: dir})
	create := postMappingChange(t, mappingChange{Action: "create", File: "A.json", Revision: getMapping(t).Revision})
	if create.StatusCode != http.StatusOK {
		t.Fatalf("create = %d %s", create.StatusCode, create.Body)
	}
	remove := postMappingChange(t, mappingChange{Action: "delete", File: "A.json", Revision: getMapping(t).Revision})
	if remove.StatusCode != http.StatusOK {
		t.Fatalf("delete = %d %s", remove.StatusCode, remove.Body)
	}
	requireDiskOrder(t, dir)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	requireMappingError(t, callManagementMethod(t, http.MethodGet, managementMappingsPath, nil), 409, "config_unavailable")
}

func requireDiskOrder(t *testing.T, dir string, want ...string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, mappingOrderFilename))
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	if err := json.Unmarshal(raw, &order); err != nil || order == nil || !slices.Equal(order, want) {
		t.Fatalf("on-disk order = %s, want %v (%v)", raw, want, err)
	}
	if _, err := os.Lstat(filepath.Join(dir, mappingPendingFilename)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pending journal remains: %v", err)
	}
	stages, err := filepath.Glob(filepath.Join(dir, mappingStagePrefix+"*"))
	if err != nil || len(stages) != 0 {
		t.Fatalf("staging directories remain: %q (%v)", stages, err)
	}
}

func TestMappingRenameDoesNotReserveOldPriority(t *testing.T) {
	setTestConfig(t, defaultPluginConfig())
	dir := t.TempDir()
	writeMappingTestFile(t, dir, "A.json", `{"same":"old"}`)
	writeMappingTestFile(t, dir, "B.json", `{"other":"second"}`)
	cfg := pluginConfig{ConfigPath: dir}
	configureForTest(t, cfg)
	rename := postMappingChange(t, mappingChange{Action: "rename", File: "A.json", NewName: "C.json", Revision: getMapping(t).Revision})
	if rename.StatusCode != http.StatusOK {
		t.Fatalf("rename = %d %s", rename.StatusCode, rename.Body)
	}
	requireDiskOrder(t, dir, "C.json", "B.json")
	writeMappingTestFile(t, dir, "A.json", `{"same":"new"}`)
	configureForTest(t, cfg)
	if doc := getMapping(t); !slices.Equal(doc.Files, []string{"C.json", "B.json", "A.json"}) {
		t.Fatalf("order after reusing name = %v", doc.Files)
	}
	requireJSONEqual(t, []byte(mappingContent(getMapping(t))), `{"same":"old","other":"second"}`)
	requireMappingError(t, callManagementMethod(t, http.MethodGet, managementMappingsPath+"?file=missing.json", nil), 404, "file_missing")
}

func TestMappingTransactionRecoveryUsesFileIdentity(t *testing.T) {
	for _, scenario := range []string{"competing target", "staged rename", "reused source", "external order", "staged order", "interrupted create", "replaced create", "interrupted delete", "replaced delete"} {
		t.Run(scenario, func(t *testing.T) {
			setTestConfig(t, defaultPluginConfig())
			dir := t.TempDir()
			const original = `{"alpha":"bravo"}`
			const external = `{"gamma":"delta"}`
			writeMappingTestFile(t, dir, "A.json", original)
			writeMappingTestFile(t, dir, "B.json", `{"other":"second"}`)
			writeMappingTestFile(t, dir, mappingOrderFilename, `["A.json","B.json"]`)
			configureForTest(t, pluginConfig{ConfigPath: dir})
			before := getMapping(t).Revision
			change := mappingChange{Action: "rename", File: "A.json", NewName: "C.json"}
			desired := []string{"C.json", "B.json"}
			switch scenario {
			case "interrupted create", "replaced create":
				change = mappingChange{Action: "create", File: "C.json"}
				desired = []string{"A.json", "B.json", "C.json"}
			case "interrupted delete", "replaced delete":
				change = mappingChange{Action: "delete", File: "A.json"}
				desired = []string{"B.json"}
			}
			lock, err := lockMappingDirectory(dir)
			if err != nil {
				t.Fatal(err)
			}
			func() {
				defer lock.close()
				snapshot, err := readMappingEditorSnapshot(dir, lock)
				if err != nil {
					t.Fatal(err)
				}
				pending, err := snapshot.prepareChange(change, []byte(external), desired)
				if err != nil {
					t.Fatal(err)
				}
				if scenario == "competing target" {
					// Identical content still belongs to the competitor.
					writeMappingTestFile(t, dir, "C.json", original)
					info, err := os.Stat(filepath.Join(dir, "C.json"))
					if err != nil {
						t.Fatal(err)
					}
					if err := pending.apply(snapshot); !errors.Is(err, errMappingFileExists) {
						t.Fatalf("apply rename = %v", err)
					}
					now, err := os.Stat(filepath.Join(dir, "C.json"))
					if err != nil || !os.SameFile(info, now) {
						t.Fatal("overwrote the racing target")
					}
					return
				}
				if scenario == "staged rename" {
					if err := moveMappingNoReplace(filepath.Join(dir, "A.json"), filepath.Join(dir, pending.Stage, "mapping")); err != nil {
						t.Fatal(err)
					}
					return
				}
				if scenario == "replaced delete" {
					// Simulate a replacement arriving after the pre-move check.
					if err := os.Remove(filepath.Join(dir, "A.json")); err != nil {
						t.Fatal(err)
					}
					writeMappingTestFile(t, dir, "A.json", external)
					if err := os.Rename(filepath.Join(dir, "A.json"), filepath.Join(dir, pending.Stage, "mapping")); err != nil {
						t.Fatal(err)
					}
					return
				}
				if err := pending.apply(snapshot); err != nil {
					t.Fatal(err)
				}
				if scenario == "reused source" || scenario == "replaced create" {
					name, content := "A.json", external
					if scenario == "replaced create" {
						name = "C.json"
						// Atomically replace the target with the same bytes and a new identity.
						writeMappingTestFile(t, dir, "external.tmp", content)
						if err := os.Rename(filepath.Join(dir, "external.tmp"), filepath.Join(dir, name)); err != nil {
							t.Fatal(err)
						}
					} else {
						writeMappingTestFile(t, dir, name, content)
					}
				}
				if scenario == "external order" {
					writeMappingTestFile(t, dir, mappingOrderFilename, `["B.json","C.json"]`)
				}
				if scenario == "staged order" {
					if err := moveMappingNoReplace(filepath.Join(dir, mappingOrderFilename), filepath.Join(dir, pending.Stage, "order-previous")); err != nil {
						t.Fatal(err)
					}
				}
			}()

			// A management read takes the same recovery path as plugin startup.
			loaded := getMapping(t)
			if loaded.Revision == before {
				t.Fatal("recovery or external change didn't invalidate the old revision")
			}
			switch scenario {
			case "competing target":
				requireDiskOrder(t, dir, "A.json", "B.json")
				for _, name := range []string{"A.json", "C.json"} {
					if content := mappingContent(getMapping(t, name)); content != original {
						t.Fatalf("%s content = %q", name, content)
					}
				}
			case "staged rename":
				requireDiskOrder(t, dir, "A.json", "B.json")
				if got := mappingContent(getMapping(t, "A.json")); got != original {
					t.Fatalf("restored A.json = %q", got)
				}
			case "staged order":
				requireDiskOrder(t, dir, "C.json", "B.json")
			case "reused source":
				requireDiskOrder(t, dir, "C.json", "B.json", "A.json")
				requireJSONEqual(t, []byte(mappingContent(loaded)), `{"alpha":"bravo","other":"second","gamma":"delta"}`)
			case "external order":
				requireDiskOrder(t, dir, "B.json", "C.json")
				if raw, err := os.ReadFile(filepath.Join(dir, mappingOrderFilename)); err != nil || string(raw) != `["B.json","C.json"]` {
					t.Fatalf("recovery rewrote external order: %q (%v)", raw, err)
				}
			case "interrupted create":
				requireDiskOrder(t, dir, desired...)
				requireJSONEqual(t, []byte(mappingContent(loaded)), `{"alpha":"bravo","other":"second","gamma":"delta"}`)
			case "replaced create":
				requireDiskOrder(t, dir, "A.json", "B.json")
			case "interrupted delete":
				requireDiskOrder(t, dir, desired...)
				requireJSONEqual(t, []byte(mappingContent(loaded)), `{"other":"second"}`)
			case "replaced delete":
				requireDiskOrder(t, dir, "A.json", "B.json")
				requireJSONEqual(t, []byte(mappingContent(loaded)), `{"gamma":"delta","other":"second"}`)
			}
			again := getMapping(t)
			if again.Revision != loaded.Revision {
				t.Fatal("completed recovery was not idempotent")
			}
		})
	}
}

func TestMappingRegisterCompletesStagedRenameWhenOldNameWasReused(t *testing.T) {
	setTestConfig(t, defaultPluginConfig())
	dir := t.TempDir()
	const oldA = `{"alpha":"original"}`
	const newA = `{"alpha":"external"}`
	writeMappingTestFile(t, dir, "A.json", oldA)
	writeMappingTestFile(t, dir, "B.json", `{"beta":"second"}`)
	writeMappingTestFile(t, dir, mappingOrderFilename, `["A.json","B.json"]`)
	lock, err := lockMappingDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	func() {
		defer lock.close()
		snapshot, err := readMappingEditorSnapshot(dir, lock)
		if err != nil {
			t.Fatal(err)
		}
		change := mappingChange{Action: "rename", File: "A.json", NewName: "C.json"}
		pending, err := snapshot.prepareChange(change, nil, []string{"C.json", "B.json"})
		if err != nil {
			t.Fatal(err)
		}
		// Stop at the fault-injection boundary between the two native moves.
		if err := moveMappingNoReplace(filepath.Join(dir, "A.json"), filepath.Join(dir, pending.Stage, "mapping")); err != nil {
			t.Fatal(err)
		}
	}()
	writeMappingTestFile(t, dir, "A.json", newA)

	config, err := yaml.Marshal(pluginConfig{ConfigPath: dir})
	if err != nil {
		t.Fatal(err)
	}
	request, err := json.Marshal(lifecycleRequest{ConfigYAML: config, SchemaVersion: rpcSchemaVersion})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := handleMethod(pluginabi.MethodPluginRegister, request); err != nil {
			t.Fatalf("register after interrupted rename: %v", err)
		}
		requireDiskOrder(t, dir, "C.json", "B.json", "A.json")
		requireJSONEqual(t, []byte(mappingContent(getMapping(t))), `{"alpha":"original","beta":"second"}`)
		for name, want := range map[string]string{"A.json": newA, "C.json": oldA} {
			if got := mappingContent(getMapping(t, name)); got != want {
				t.Fatalf("%s = %q, want %q", name, got, want)
			}
		}
	}
}

func TestReadOnlyMappingDirectoryLoadsWithoutCreatingLockFile(t *testing.T) {
	setTestConfig(t, defaultPluginConfig())
	dir := t.TempDir()
	writeMappingTestFile(t, dir, "A.json", `{"alpha":"bravo"}`)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	configureForTest(t, pluginConfig{ConfigPath: dir})
	if got := getMapping(t, "A.json"); !got.Editable || mappingContent(got) != `{"alpha":"bravo"}` {
		t.Fatal("could not read regular mapping from read-only directory")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "A.json" {
		t.Fatalf("directory loading created files: %v (%v)", entries, err)
	}
}

func TestOversizedMappingSupportsMetadataAndFileOperations(t *testing.T) {
	setTestConfig(t, defaultPluginConfig())
	dir := t.TempDir()
	giant := strings.Repeat("x", maxMappingFileSize)
	big := `{"large":"` + giant + `","fixed":"shared"}`
	writeMappingTestFile(t, dir, "big.json", big)
	writeMappingTestFile(t, dir, "small.json", `{"tiny":"initial"}`)
	configureForTest(t, pluginConfig{ConfigPath: dir})
	doc := getMapping(t, "big.json")
	if doc.Content != nil || doc.Editable || doc.Size != int64(len(big)) || currentStatistics().MappingCount != 3 {
		t.Fatalf("oversized file = %+v, live rule count = %d", doc, currentStatistics().MappingCount)
	}
	list := callManagementMethod(t, http.MethodGet, managementMappingsPath+"?view=list", nil)
	var listing mappingConfigDocument
	if err := json.Unmarshal(list.Body, &listing); err != nil || list.StatusCode != 200 || listing.Content != nil || !slices.Equal(listing.Files, doc.Files) {
		t.Fatalf("listing = %d %s (%v)", list.StatusCode, list.Body, err)
	}
	small := getMapping(t, "small.json")
	if !small.Editable || small.Revision != doc.Revision {
		t.Fatalf("small body affected by large neighbor: %+v", small)
	}

	// The hash detects in-place changes even when size and mtime are restored.
	info, err := os.Stat(filepath.Join(dir, "big.json"))
	if err != nil {
		t.Fatal(err)
	}
	writeMappingTestFile(t, dir, "big.json", strings.Replace(big, "shared", "alias!", 1))
	if err := os.Chtimes(filepath.Join(dir, "big.json"), info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	content := `{"tiny":"changed"}`
	change := mappingChange{Action: "update", File: "small.json", Content: &content, Revision: small.Revision}
	requireMappingError(t, postMappingChange(t, change), 409, "config_changed")

	change.Revision = getMapping(t, "small.json").Revision
	collision := `{"conflict":"alias!","literal":"BIG_alias!"}`
	change.Content = &collision
	requireMappingError(t, postMappingChange(t, change), 400, "invalid_config")
	change.Content = &content
	if resp := postMappingChange(t, change); resp.StatusCode != http.StatusOK {
		t.Fatalf("save small file = %d %s", resp.StatusCode, resp.Body)
	}
	effective, _ := state.config.Load().rules.match("large")
	if effective == nil || effective.upstream != giant {
		t.Fatal("lost large rule while saving small file")
	}

	// Operate on the large file without loading or uploading its body.
	for _, change := range []mappingChange{
		{Action: "rename", File: "big.json", NewName: "moved.json"},
		{Action: "reorder", File: "moved.json", Order: []string{"small.json", "moved.json"}},
		{Action: "delete", File: "moved.json"},
	} {
		change.Revision = getMapping(t, "small.json").Revision
		if resp := postMappingChange(t, change); resp.StatusCode != http.StatusOK {
			t.Fatalf("%s oversized file = %d %s", change.Action, resp.StatusCode, resp.Body)
		}
	}
	requireDiskOrder(t, dir, "small.json")
}

func TestMergedPreviewIsWithheldAboveFourMiB(t *testing.T) {
	setTestConfig(t, defaultPluginConfig())
	dir := t.TempDir()
	valueA, valueB := strings.Repeat("a", 3<<20), strings.Repeat("b", 2<<20)
	writeMappingTestFile(t, dir, "A.json", `{"first":"`+valueA+`"}`)
	writeMappingTestFile(t, dir, "B.json", `{"second":"`+valueB+`"}`)
	configureForTest(t, pluginConfig{ConfigPath: dir})
	for _, name := range []string{"A.json", "B.json"} {
		if file := getMapping(t, name); !file.Editable || file.Content == nil {
			t.Fatalf("%s should be editable", name)
		}
	}
	preview := getMapping(t)
	if !preview.Truncated || preview.Content != nil || preview.Editable {
		t.Fatalf("merged preview should be withheld above the editor limit: %+v", preview)
	}
}

func TestMappingDirectoryLockSubprocess(t *testing.T) {
	dir := os.Getenv("KEYWORD_REPLACER_TEST_LOCK_DIR")
	if dir == "" {
		return
	}
	lock, err := lockMappingDirectory(dir)
	if err != nil || lock == nil {
		t.Fatalf("lock directory: %v", err)
	}
	defer lock.close()
	snapshot, err := readMappingEditorSnapshot(dir, lock)
	if err != nil {
		t.Fatal(err)
	}
	order := slices.Clone(snapshot.priority)
	order[slices.Index(order, "A.json")] = "C.json"
	_, err = snapshot.prepareChange(mappingChange{Action: "rename", File: "A.json", NewName: "C.json"}, nil, order)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(os.Stdout, "journal ready")
	// The parent terminates this process while we still own the directory lock.
	_, _ = io.Copy(io.Discard, os.Stdin)
}

func TestMappingReadWaitsForOtherProcessThenRecoversAfterExit(t *testing.T) {
	setTestConfig(t, defaultPluginConfig())
	dir := t.TempDir()
	writeMappingTestFile(t, dir, "A.json", `{"alpha":"bravo"}`)
	writeMappingTestFile(t, dir, mappingOrderFilename, `["A.json"]`)
	configureForTest(t, pluginConfig{ConfigPath: dir})

	command := exec.Command(os.Args[0], "-test.run=^TestMappingDirectoryLockSubprocess$")
	command.Env = append(os.Environ(), "KEYWORD_REPLACER_TEST_LOCK_DIR="+dir)
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	command.Stderr = os.Stderr
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = command.Process.Kill()
		_ = command.Wait()
	}()
	ready := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(stdout).ReadString('\n')
		ready <- strings.TrimSpace(line)
	}()
	select {
	case line := <-ready:
		if line != "journal ready" {
			t.Fatalf("subprocess readiness: %q", line)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("subprocess never reached the journal")
	}
	result := make(chan error, 1)
	go func() {
		_, err := readMappingConfigDocument("", true)
		result <- err
	}()
	select {
	case err := <-result:
		t.Fatalf("GET read a live transaction before process exit: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if _, err := os.Stat(filepath.Join(dir, mappingPendingFilename)); err != nil {
		t.Fatalf("GET removed the active journal: %v", err)
	}
	if err := command.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = command.Wait()
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("directory lock remained after process exit")
	}
	requireDiskOrder(t, dir, "A.json")
}

func TestMappingReadReportsBusyLock(t *testing.T) {
	setTestConfig(t, defaultPluginConfig())
	dir := t.TempDir()
	writeMappingTestFile(t, dir, "A.json", `{"alpha":"bravo"}`)
	configureForTest(t, pluginConfig{ConfigPath: dir})

	command := exec.Command(os.Args[0], "-test.run=^TestMappingDirectoryLockSubprocess$")
	command.Env = append(os.Environ(), "KEYWORD_REPLACER_TEST_LOCK_DIR="+dir)
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	command.Stderr = os.Stderr
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = command.Process.Kill()
		_ = command.Wait()
	}()
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "journal ready" {
		t.Fatalf("subprocess readiness: %q (%v)", line, err)
	}

	start := time.Now()
	_, err = readMappingConfigDocument("", true)
	if !errors.Is(err, errMappingLockBusy) {
		t.Fatalf("read error = %v, want a busy lock", err)
	}
	if elapsed := time.Since(start); elapsed < mappingLockTimeout {
		t.Fatalf("read gave up after %v, before the %v lock timeout", elapsed, mappingLockTimeout)
	}
	if _, err := os.Stat(filepath.Join(dir, mappingPendingFilename)); err != nil {
		t.Fatalf("busy read touched the live journal: %v", err)
	}
}

func TestRecoveredPendingJournalIsClearedBeforePublish(t *testing.T) {
	setTestConfig(t, defaultPluginConfig())
	dir := t.TempDir()
	writeMappingTestFile(t, dir, "A.json", `{"alpha":"bravo"}`)
	configureForTest(t, pluginConfig{ConfigPath: dir})
	lock, err := lockMappingDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.close()
	snapshot, err := readMappingEditorSnapshot(dir, lock)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := snapshot.prepareChange(mappingChange{Action: "create", File: "B.json"}, []byte(`{"gamma":"delta"}`), []string{"A.json", "B.json"}); err != nil {
		t.Fatal(err)
	}
	recovered, cfg, err := currentMappingEditorSnapshot(state.config.Load(), lock)
	if err != nil {
		t.Fatal(err)
	}
	if recovered.pending != nil {
		t.Fatal("recovered journal left pending state for a later reload")
	}
	if _, err := recovered.publish(cfg); err != nil {
		t.Fatalf("second publish after recovery failed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, mappingPendingFilename)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pending journal still exists: %v", err)
	}
}
