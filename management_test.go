package main

import (
	"bytes"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestManagementRegistrationDeclaresEditorAndStats(t *testing.T) {
	raw, errMarshal := json.Marshal(pluginapi.ManagementRegistrationRequest{
		BasePath:         "/v0/management",
		ResourceBasePath: "/v0/resource/plugins/" + pluginID,
	})
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	responseRaw, errHandle := handleMethod(pluginabi.MethodManagementRegister, raw)
	if errHandle != nil {
		t.Fatal(errHandle)
	}
	got := decodeEnvelopeResult[nativeManagementRegistration](t, responseRaw)
	if len(got.Routes) != 6 {
		t.Fatalf("management routes = %+v, want 6", got.Routes)
	}
	wantRoutes := map[string]string{
		"bridge GET mapping":  http.MethodGet + " /" + pluginID + "/mapping-files",
		"bridge POST mapping": http.MethodPost + " /" + pluginID + "/mapping-files",
		"bridge GET stats":    http.MethodGet + " /" + pluginID + "/stats",
		"bridge recommend":    http.MethodPost + " /" + pluginID + "/recommend",
		"bridge preview":      http.MethodPost + " /" + pluginID + "/preview",
		"bridge stats reset":  http.MethodPost + " /" + pluginID + "/stats/reset",
	}
	seenRoutes := make(map[string]bool, len(got.Routes))
	for _, route := range got.Routes {
		seenRoutes[route.Method+" "+route.Path] = true
	}
	for name, route := range wantRoutes {
		if !seenRoutes[route] {
			t.Errorf("missing %s route %q in %+v", name, route, got.Routes)
		}
	}
	if len(got.Resources) != 1 || got.Resources[0].Path != "/settings" || got.Resources[0].Menu == "" {
		t.Fatalf("management resources = %+v, want settings menu", got.Resources)
	}
	for _, path := range []string{"/v0/management/plugins/keyword-replacer/stats", "/v0/management/keyword-replacer/mapping-config"} {
		if r := callManagementMethod(t, http.MethodGet, path, nil); r.StatusCode != http.StatusNotFound {
			t.Fatalf("retired route still active: %s (%d)", path, r.StatusCode)
		}
	}
}

func TestManagementResourceServesEmbeddedEditor(t *testing.T) {
	response := callManagementMethod(t, http.MethodGet, resourceSettingsPath, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("resource status = %d, want %d", response.StatusCode, http.StatusOK)
	}
	if got := response.Headers.Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
		t.Fatalf("resource content type = %q, want HTML", got)
	}
	body := string(response.Body)
	for _, want := range []string{
		"Keyword Replacer",
		managementMappingsPath,
		managementStatsPath,
		"enc::v2::",
		"自动复用 CPAMP 当前登录态",
		"enc::v2::",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("resource page does not contain %q", want)
		}
	}
	for _, unwanted := range []string{`id="managementKey"`, "请输入管理密钥"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("resource page still contains repeated-auth UI %q", unwanted)
		}
	}
}

func TestMappingConfigContentRoundTripsUTF8(t *testing.T) {
	setTestConfig(t, defaultPluginConfig())
	configPath := filepath.Join(t.TempDir(), "keyword-replacer.json")
	original := []byte(`{
  "quote\"key": "value & <tag> 'single'",
  "中文输入<&>": "中文输出 &lt;tag&gt;"
}`)
	if errWrite := os.WriteFile(configPath, original, 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	configureForTest(t, pluginConfig{ConfigPath: filepath.Dir(configPath)})

	response := callManagementMethod(t, http.MethodGet, managementMappingsPath+"?file="+filepath.Base(configPath), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("read status = %d, body = %s", response.StatusCode, response.Body)
	}
	var document mappingConfigDocument
	if errUnmarshal := json.Unmarshal(response.Body, &document); errUnmarshal != nil {
		t.Fatal(errUnmarshal)
	}
	if mappingContent(document) != string(original) {
		t.Fatalf("content = %q, want %q", mappingContent(document), original)
	}
	response = postMapping(t, document.Revision, []byte(mappingContent(document)))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("save status = %d, body = %s", response.StatusCode, response.Body)
	}
	if errUnmarshal := json.Unmarshal(response.Body, &document); errUnmarshal != nil {
		t.Fatal(errUnmarshal)
	}
	wantSaved := string(original) + "\n"
	if mappingContent(document) != wantSaved {
		t.Fatalf("saved response content = %q, want %q", mappingContent(document), wantSaved)
	}
	saved, errRead := os.ReadFile(configPath)
	if errRead != nil {
		t.Fatal(errRead)
	}
	if string(saved) != wantSaved {
		t.Fatalf("saved file = %q, want %q", saved, wantSaved)
	}
}

func TestManagementUpdatesMappingFileAndStatistics(t *testing.T) {
	setTestConfig(t, defaultPluginConfig())
	configPath := filepath.Join(t.TempDir(), "keyword-replacer.json")
	if errWrite := os.WriteFile(configPath, []byte(`{"alpha":"bravo"}`), 0o640); errWrite != nil {
		t.Fatal(errWrite)
	}
	configureForTest(t, pluginConfig{ConfigPath: filepath.Dir(configPath)})

	readResponse := callManagementMethod(t, http.MethodGet, managementMappingsPath+"?file="+filepath.Base(configPath), nil)
	if readResponse.StatusCode != http.StatusOK {
		t.Fatalf("read status = %d, body = %s", readResponse.StatusCode, readResponse.Body)
	}
	var before mappingConfigDocument
	if errUnmarshal := json.Unmarshal(readResponse.Body, &before); errUnmarshal != nil {
		t.Fatal(errUnmarshal)
	}
	if before.ConfigPath != filepath.Dir(configPath) || before.File != filepath.Base(configPath) ||
		!strings.Contains(mappingContent(before), "alpha") {
		t.Fatalf("mapping document = %+v", before)
	}

	updated := []byte(`{"gamma":"delta","orange":"violet"}`)
	updateResponse := postMapping(t, before.Revision, updated)
	if updateResponse.StatusCode != http.StatusOK {
		t.Fatalf("update status = %d, body = %s", updateResponse.StatusCode, updateResponse.Body)
	}
	info, errStat := os.Stat(configPath)
	if errStat != nil {
		t.Fatal(errStat)
	}
	if got := info.Mode().Perm(); got != 0o640 {
		t.Fatalf("mapping mode = %o, want 340", got)
	}
	onDisk, errRead := os.ReadFile(configPath)
	if errRead != nil {
		t.Fatal(errRead)
	}
	if !strings.Contains(string(onDisk), `"gamma":"delta"`) {
		t.Fatalf("mapping file = %s", onDisk)
	}

	request := callRequestInterceptor(t, "managed-config", `{"input":"gamma"}`)
	if got, want := string(request.Body), `{"input":"delta"}`; got != want {
		t.Fatalf("request body = %q, want %q", got, want)
	}
	response := callResponseInterceptor(t, "managed-config", `{"output_text":"delta"}`)
	if got, want := string(response.Body), `{"output_text":"gamma"}`; got != want {
		t.Fatalf("response body = %q, want %q", got, want)
	}

	statsResponse := callManagementMethod(t, http.MethodGet, managementStatsPath, nil)
	if statsResponse.StatusCode != http.StatusOK {
		t.Fatalf("stats status = %d, body = %s", statsResponse.StatusCode, statsResponse.Body)
	}
	var stats statisticsDocument
	if errUnmarshal := json.Unmarshal(statsResponse.Body, &stats); errUnmarshal != nil {
		t.Fatal(errUnmarshal)
	}
	if stats.MaskOperations != 1 || stats.UnmaskOperations != 1 || stats.MappingCount != 2 {
		t.Fatalf("statistics = %+v, want mask=1 unmask=1 mappings=2", stats)
	}
}

func TestManagementRejectsInvalidMappingWithoutChangingFile(t *testing.T) {
	setTestConfig(t, defaultPluginConfig())
	configPath := filepath.Join(t.TempDir(), "keyword-replacer.json")
	original := []byte(`{"alpha":"bravo"}`)
	if errWrite := os.WriteFile(configPath, original, 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	configureForTest(t, pluginConfig{ConfigPath: filepath.Dir(configPath)})

	response := postMapping(
		t, getMapping(t).Revision,
		[]byte(`{"alpha":"shared","bravo":"shared"}`),
	)
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid update status = %d, want %d; body = %s", response.StatusCode, http.StatusBadRequest, response.Body)
	}
	onDisk, errRead := os.ReadFile(configPath)
	if errRead != nil {
		t.Fatal(errRead)
	}
	if string(onDisk) != string(original) {
		t.Fatalf("mapping file changed after rejected update: %s", onDisk)
	}

	request := callRequestInterceptor(t, "unchanged-config", `{"input":"alpha"}`)
	if got, want := string(request.Body), `{"input":"bravo"}`; got != want {
		t.Fatalf("request body = %q, want %q", got, want)
	}
}

func callManagementMethod(t *testing.T, method, path string, body []byte) pluginapi.ManagementResponse {
	t.Helper()
	target, err := url.ParseRequestURI(path)
	if err != nil {
		t.Fatal(err)
	}
	request := pluginapi.ManagementRequest{
		Method: method,
		Path:   target.Path,
		Query:  target.Query(),
		Body:   body,
	}
	raw, errMarshal := json.Marshal(request)
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	responseRaw, errHandle := handleMethod(pluginabi.MethodManagementHandle, raw)
	if errHandle != nil {
		t.Fatal(errHandle)
	}
	return decodeEnvelopeResult[pluginapi.ManagementResponse](t, responseRaw)
}

func getMapping(t *testing.T, files ...string) mappingConfigDocument {
	t.Helper()
	path := managementMappingsPath
	if len(files) != 0 {
		path += "?file=" + url.QueryEscape(files[0])
	}
	response := callManagementMethod(t, http.MethodGet, path, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("GET status %d: %s", response.StatusCode, response.Body)
	}
	var document mappingConfigDocument
	if err := json.Unmarshal(response.Body, &document); err != nil || document.Revision == "" {
		t.Fatalf("GET missing revision: %v", err)
	}
	return document
}

func mappingContent(document mappingConfigDocument) string {
	if document.Content == nil {
		return ""
	}
	return *document.Content
}

func postMappingChange(t *testing.T, change mappingChange) pluginapi.ManagementResponse {
	t.Helper()
	body, err := json.Marshal(change)
	if err != nil {
		t.Fatal(err)
	}
	return callManagementMethod(t, http.MethodPost, managementMappingsPath, body)
}

func postMapping(t *testing.T, revision string, body []byte) pluginapi.ManagementResponse {
	t.Helper()
	content := string(body)
	return postMappingChange(t, mappingChange{Action: "update", File: getMapping(t).Files[0], Revision: revision, Content: &content})
}

func TestMappingSaveUsesEffectiveRules(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		name := "mapping-only"
		var rules []orderedRule
		if enabled {
			name = "custom-rule"
			rules = []orderedRule{{Type: "inject", Target: "last-user", Text: "INJECTED"}}
		}
		t.Run(name, func(t *testing.T) {
			setTestConfig(t, defaultPluginConfig())
			path := filepath.Join(t.TempDir(), "mappings.json")
			original := `{"alpha":"bravo"}`
			if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := pluginConfig{ConfigPath: filepath.Dir(path), Rules: rules}
			configureForTest(t, cfg)
			inFlight := callRequestInterceptor(t, "pending", `{"input":"alpha"}`)
			if !strings.Contains(string(inFlight.Body), "bravo") {
				t.Fatalf("initial mapping: %s", inFlight.Body)
			}
			update := postMapping(t, getMapping(t).Revision, []byte(`{}`))
			onDisk, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if update.StatusCode != 200 || string(onDisk) != "{}\n" || currentStatistics().MappingCount != 0 {
				t.Fatalf("save %d, disk %s, mappings %d", update.StatusCode, onDisk, currentStatistics().MappingCount)
			}
			if enabled {
				if len(state.config.Load().injectRules) != 1 || state.config.Load().injectRules[0].text != "INJECTED" {
					t.Fatal("lost custom rules")
				}
			}
			configureForTest(t, cfg)
			if out := callResponseInterceptor(t, "pending", `{"output_text":"bravo"}`); string(out.Body) != `{"output_text":"alpha"}` {
				t.Fatalf("lost in-flight mapping: %s", out.Body)
			}
		})
	}
}

func TestMappingSaveRejectsStaleRevisions(t *testing.T) {
	setTestConfig(t, defaultPluginConfig())
	dirA, dirB := t.TempDir(), t.TempDir()
	original := []byte(`{"alpha":"bravo"}`)
	updated := []byte(`{"omega":"delta"}`)
	pathA, pathB := filepath.Join(dirA, "a.json"), filepath.Join(dirB, "b.json")
	for _, path := range []string{pathA, pathB} {
		if err := os.WriteFile(path, original, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	configureForTest(t, pluginConfig{ConfigPath: dirA})
	readA := getMapping(t, filepath.Base(pathA))
	configureForTest(t, pluginConfig{ConfigPath: dirB})
	updatedContent := string(updated)
	post := postMappingChange(t, mappingChange{Action: "update", File: readA.File, Revision: readA.Revision, Content: &updatedContent})
	if post.StatusCode != http.StatusConflict {
		t.Fatalf("old bridge page save returned %d: %s", post.StatusCode, post.Body)
	}
	if raw, err := os.ReadFile(pathB); err != nil || !bytes.Equal(raw, original) {
		t.Fatalf("changed the newly selected file: %q, %v", raw, err)
	}
	configureForTest(t, pluginConfig{ConfigPath: dirA})
	if stale := postMapping(t, readA.Revision, updated); stale.StatusCode != http.StatusConflict {
		t.Fatalf("A → B → A accepted the original revision: %d", stale.StatusCode)
	}
	revision := getMapping(t).Revision
	replacement := filepath.Join(dirA, "replacement.tmp")
	if err := os.WriteFile(replacement, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, pathA); err != nil {
		t.Fatal(err)
	}
	if stale := postMapping(t, revision, updated); stale.StatusCode != http.StatusConflict {
		t.Fatalf("same bytes at a new inode accepted the original revision: %d", stale.StatusCode)
	}
	if missing := callManagementMethod(t, http.MethodPost, managementMappingsPath, updated); missing.StatusCode != http.StatusPreconditionRequired {
		t.Fatalf("unconditional save returned %d", missing.StatusCode)
	}

	revision = getMapping(t).Revision
	other := []byte(`{"north":"south"}`)
	results := make(chan int, 2)
	for _, candidate := range []string{string(updated), string(other)} {
		body, err := json.Marshal(mappingChange{Action: "update", File: readA.File, Revision: revision, Content: &candidate})
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			_, failure := updateMappingConfigDocument(body)
			if failure != nil {
				results <- failure.status
				return
			}
			results <- http.StatusOK
		}()
	}
	a, b := <-results, <-results
	if min(a, b) != http.StatusOK || max(a, b) != http.StatusConflict {
		t.Fatalf("concurrent save statuses = %d, %d", a, b)
	}
	reloaded := getMapping(t)
	if retry := postMapping(t, reloaded.Revision, original); retry.StatusCode != http.StatusOK {
		t.Fatalf("bridge save after re-reading returned %d: %s", retry.StatusCode, retry.Body)
	}
}

func TestMappingSaveFourMiBWithoutFinalLF(t *testing.T) {
	setTestConfig(t, defaultPluginConfig())
	path := filepath.Join(t.TempDir(), "mappings.json")
	body := []byte(`{"alpha":"bravo"}`)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	configureForTest(t, pluginConfig{ConfigPath: filepath.Dir(path)})
	revision := getMapping(t).Revision
	exact := append(bytes.Repeat([]byte(" "), maxMappingFileSize-len(body)), body...)
	if response := postMapping(t, revision, exact); response.StatusCode != http.StatusOK {
		t.Fatalf("4 MiB save returned %d", response.StatusCode)
	}
	saved := getMapping(t, filepath.Base(path))
	if mappingContent(saved) != string(exact) || saved.Revision == revision {
		t.Fatal("4 MiB content or its new revision did not round-trip")
	}
	if response := postMapping(t, saved.Revision, append(exact, '\n')); response.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized save returned %d", response.StatusCode)
	}
	if current := getMapping(t, filepath.Base(path)); !reflect.DeepEqual(current, saved) {
		t.Fatal("oversized save changed the persisted content or revision")
	}
}

func TestMappingSaveValidatesDirectoryAndWritesOnlySelectedFile(t *testing.T) {
	setTestConfig(t, defaultPluginConfig())
	dir := t.TempDir()
	firstName, secondName := "A.json", "工具 2.json"
	firstPath, secondPath := filepath.Join(dir, firstName), filepath.Join(dir, secondName)
	for path, content := range map[string]string{firstPath: `{"alpha":"bravo"}`, secondPath: `{"gamma":"delta"}`} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	configureForTest(t, pluginConfig{ConfigPath: dir})
	first := getMapping(t)
	if first.File != "" || !reflect.DeepEqual(first.Files, []string{firstName, secondName}) || currentStatistics().MappingCount != 2 {
		t.Fatalf("default mapping document = %+v", first)
	}
	selectedURL := managementMappingsPath + "?file=" + url.QueryEscape(secondName)
	readSelected := func() mappingConfigDocument {
		t.Helper()
		response := callManagementMethod(t, http.MethodGet, selectedURL, nil)
		var document mappingConfigDocument
		if err := json.Unmarshal(response.Body, &document); response.StatusCode != http.StatusOK || err != nil || document.File != secondName {
			t.Fatalf("select file returned %d: %s (%v)", response.StatusCode, response.Body, err)
		}
		return document
	}
	post := func(revision, content string) pluginapi.ManagementResponse {
		t.Helper()
		return postMappingChange(t, mappingChange{Action: "update", File: secondName, Revision: revision, Content: &content})
	}
	second := readSelected()
	if second.Revision != first.Revision {
		t.Fatalf("files share one directory revision: %q vs %q", first.Revision, second.Revision)
	}
	if got := post(second.Revision, `{"new":"bravo","literal":"A_bravo"}`); got.StatusCode != http.StatusBadRequest ||
		!strings.Contains(string(got.Body), firstName) || !strings.Contains(string(got.Body), secondName) {
		t.Fatalf("literal collision with a generated target returned %d: %s", got.StatusCode, got.Body)
	}
	firstUpdated := `{"alpha":"updated"}`
	if err := os.WriteFile(firstPath, []byte(firstUpdated), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := post(second.Revision, `{"new":"value"}`); got.StatusCode != http.StatusConflict {
		t.Fatalf("save after sibling changed returned %d", got.StatusCode)
	}
	if got := post(readSelected().Revision, `{"new":"value"}`); got.StatusCode != http.StatusOK {
		t.Fatalf("save selected file returned %d: %s", got.StatusCode, got.Body)
	}
	for path, want := range map[string]string{firstPath: firstUpdated, secondPath: `{"new":"value"}` + "\n"} {
		if raw, err := os.ReadFile(path); string(raw) != want || err != nil {
			t.Fatalf("%s = %q, want %q (%v)", path, raw, want, err)
		}
	}
	request := callRequestInterceptor(t, "merged-after-save", `{"input":"alpha new"}`)
	if got, want := string(request.Body), `{"input":"updated value"}`; got != want {
		t.Fatalf("request after save = %s, want %s", got, want)
	}
}

func TestManagementCreatesRenamesAndDeletesMappingFiles(t *testing.T) {
	setTestConfig(t, defaultPluginConfig())
	dir := filepath.Join(t.TempDir(), "keyword-replacer")
	configureForTest(t, pluginConfig{ConfigPath: dir})
	empty := getMapping(t)
	if empty.File != "" || len(empty.Files) != 0 || empty.ConfigPath != dir {
		t.Fatalf("empty directory document = %+v", empty)
	}
	const firstName = "客户端兼容.json"
	const renamed = "旧客户端.json"
	content := `{"alpha":"bravo"}`
	apply := func(change mappingChange, status int) pluginapi.ManagementResponse {
		t.Helper()
		response := postMappingChange(t, change)
		if response.StatusCode != status {
			t.Fatalf("%s %q returned %d, want %d: %s", change.Action, change.File, response.StatusCode, status, response.Body)
		}
		return response
	}
	apply(mappingChange{Action: "create", File: "../outside.json", Revision: empty.Revision}, http.StatusBadRequest)
	apply(mappingChange{Action: "create", File: firstName, Content: &content, Revision: empty.Revision}, http.StatusOK)
	created := getMapping(t, firstName)
	if created.File != firstName || mappingContent(created) != content+"\n" || currentStatistics().MappingCount != 1 {
		t.Fatalf("created mappings = %+v", created)
	}
	apply(mappingChange{Action: "delete", File: firstName, Revision: empty.Revision}, http.StatusConflict)
	apply(mappingChange{Action: "create", File: firstName, Revision: created.Revision}, http.StatusConflict)
	apply(mappingChange{Action: "create", File: "工具命名.json", Revision: created.Revision}, http.StatusOK)
	withSibling := getMapping(t)
	apply(mappingChange{Action: "rename", File: firstName, NewName: "工具命名.json", Revision: withSibling.Revision}, http.StatusConflict)
	rename := apply(mappingChange{Action: "rename", File: firstName, NewName: renamed, Revision: withSibling.Revision}, http.StatusOK)
	var renamedDocument mappingConfigDocument
	if err := json.Unmarshal(rename.Body, &renamedDocument); err != nil || renamedDocument.File != renamed || mappingContent(renamedDocument) != mappingContent(created) {
		t.Fatalf("renamed mappings = %+v (%v)", renamedDocument, err)
	}
	if _, err := os.Stat(filepath.Join(dir, firstName)); !os.IsNotExist(err) {
		t.Fatalf("old filename remains: %v", err)
	}
	request := callRequestInterceptor(t, "renamed-mapping", `{"input":"alpha"}`)
	if got := string(request.Body); got != `{"input":"bravo"}` {
		t.Fatalf("renamed mapping produced %s", got)
	}
	apply(mappingChange{Action: "delete", File: "工具命名.json", Revision: renamedDocument.Revision}, http.StatusOK)
	deleted := apply(mappingChange{Action: "delete", File: renamed, Revision: getMapping(t).Revision}, http.StatusOK)
	var deletedDocument mappingConfigDocument
	if err := json.Unmarshal(deleted.Body, &deletedDocument); err != nil || deletedDocument.File != "" || len(deletedDocument.Files) != 0 || currentStatistics().MappingCount != 0 {
		t.Fatalf("final directory = %+v (%v)", deletedDocument, err)
	}
	if _, err := os.Stat(filepath.Join(dir, renamed)); !os.IsNotExist(err) {
		t.Fatalf("deleted filename remains: %v", err)
	}
}

func TestMappingPriorityChangesPreviewAndSurvivesReload(t *testing.T) {
	setTestConfig(t, defaultPluginConfig())
	dir := t.TempDir()
	const first, second = "A.json", "B.json"
	for name, content := range map[string]string{first: `{"abc":"xyz","unique":"lmn"}`, second: `{"abc":"lmn"}`} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := pluginConfig{ConfigPath: dir}
	configureForTest(t, cfg)
	checkPreview := func(order []string, want string) mappingConfigDocument {
		t.Helper()
		document := getMapping(t)
		if document.File != "" || !reflect.DeepEqual(document.Files, order) {
			t.Fatalf("merged document = %+v, want order %v", document, order)
		}
		requireJSONEqual(t, []byte(mappingContent(document)), want)
		return document
	}
	initial := checkPreview([]string{first, second}, `{"abc":"xyz","unique":"lmn"}`)
	request := callRequestInterceptor(t, "before-reorder", `{"input":"abc"}`)
	requireJSONEqual(t, request.Body, `{"input":"xyz"}`)
	reorder := func(revision string, order ...string) pluginapi.ManagementResponse {
		t.Helper()
		return postMappingChange(t, mappingChange{Action: "reorder", Revision: revision, Order: order})
	}
	if result := reorder(initial.Revision, second, second); result.StatusCode != http.StatusBadRequest {
		t.Fatalf("duplicate filenames: %d %s", result.StatusCode, result.Body)
	}
	if result := reorder(initial.Revision, second, first); result.StatusCode != http.StatusOK {
		t.Fatalf("reorder creates distinct aliases: %d %s", result.StatusCode, result.Body)
	}
	prefixed := checkPreview([]string{second, first}, `{"abc":"B_lmn","unique":"A_lmn"}`)
	if got := reorder(initial.Revision, first, second); got.StatusCode != http.StatusConflict {
		t.Fatalf("stale reorder: %d %s", got.StatusCode, got.Body)
	}

	contentA := `{"abc":"xyz"}`
	if result := postMappingChange(t, mappingChange{Action: "update", File: first, Revision: prefixed.Revision, Content: &contentA}); result.StatusCode != http.StatusOK {
		t.Fatalf("remove repeated value: %d %s", result.StatusCode, result.Body)
	}
	current := checkPreview([]string{second, first}, `{"abc":"lmn"}`)
	requireJSONEqual(t, callResponseInterceptor(t, "before-reorder", `{"output_text":"xyz"}`).Body, `{"output_text":"abc"}`)
	requireJSONEqual(t, callRequestInterceptor(t, "after-reorder", `{"input":"abc"}`).Body, `{"input":"lmn"}`)
	requireJSONEqual(t, callResponseInterceptor(t, "after-reorder", `{"output_text":"lmn"}`).Body, `{"output_text":"abc"}`)
	configureForTest(t, cfg)
	checkPreview([]string{second, first}, `{"abc":"lmn"}`)

	const third, renamed = "00.json", "Z.json"
	content := `{"abc":"new"}`
	if result := postMappingChange(t, mappingChange{Action: "create", File: third, Content: &content, Revision: current.Revision}); result.StatusCode != http.StatusOK {
		t.Fatalf("append file: %d %s", result.StatusCode, result.Body)
	}
	appended := checkPreview([]string{second, first, third}, `{"abc":"lmn"}`)
	if result := postMappingChange(t, mappingChange{Action: "rename", File: second, NewName: renamed, Revision: appended.Revision}); result.StatusCode != http.StatusOK {
		t.Fatalf("rename: %d %s", result.StatusCode, result.Body)
	}
	configureForTest(t, cfg)
	current = checkPreview([]string{renamed, first, third}, `{"abc":"lmn"}`)
	if result := postMappingChange(t, mappingChange{Action: "delete", File: renamed, Revision: current.Revision}); result.StatusCode != http.StatusOK {
		t.Fatalf("delete higher priority file: %d %s", result.StatusCode, result.Body)
	}
	checkPreview([]string{first, third}, `{"abc":"xyz"}`)
}

func TestMappingPrefixesDisambiguateRequestAndResponse(t *testing.T) {
	setTestConfig(t, defaultPluginConfig())
	dir := t.TempDir()
	const original = `{"xyz":"abc","unique":"plain"}`
	for name, content := range map[string]string{"example.json": original, "other.json": `{"lmn":"abc"}`} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	configureForTest(t, pluginConfig{ConfigPath: dir})
	merged := getMapping(t)
	requireJSONEqual(t, []byte(mappingContent(merged)), `{"xyz":"EXAMPLE_abc","lmn":"OTHER_abc","unique":"plain"}`)
	requireJSONEqual(t, []byte(mappingContent(getMapping(t, "example.json"))), original)

	request := callRequestInterceptor(t, "prefixed-mappings", `{"input":"xyz lmn unique"}`)
	requireJSONEqual(t, request.Body, `{"input":"EXAMPLE_abc OTHER_abc plain"}`)
	response := callResponseInterceptor(t, "prefixed-mappings", `{"output_text":"OTHER_abc EXAMPLE_abc plain"}`)
	requireJSONEqual(t, response.Body, `{"output_text":"lmn xyz unique"}`)

	if result := postMappingChange(t, mappingChange{Action: "rename", File: "example.json", NewName: "renamed.json", Revision: merged.Revision}); result.StatusCode != http.StatusOK {
		t.Fatalf("rename prefixed file: %d %s", result.StatusCode, result.Body)
	}
	requireJSONEqual(t, []byte(mappingContent(getMapping(t))), `{"xyz":"RENAMED_abc","lmn":"OTHER_abc","unique":"plain"}`)
}
