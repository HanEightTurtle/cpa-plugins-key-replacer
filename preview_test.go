package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func simulate(t *testing.T, req previewRequest, want int) previewResult {
	t.Helper()
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	reply := callManagementMethod(t, "POST", managementPreviewPath, raw)
	if reply.StatusCode != want {
		t.Fatalf("preview returned %d: %.300s", reply.StatusCode, reply.Body)
	}
	var result previewResult
	if err := json.Unmarshal(reply.Body, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestPreviewRoundTripIsolation(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"private", "public"}, {"pri", "short"}, {"公", "A"}}})
	text := simulate(t, previewRequest{Text: "公 private public"}, 200)
	if text.Equal || text.Masked != "A public public" || text.Restored != "公 private private" || text.Count != 2 || text.Hits[1].InputStart != 4 || text.Hits[1].OutputStart != 2 {
		t.Fatalf("%+v", text)
	}
	tool := simulate(t, previewRequest{Text: `{"id": "private","data":["private",9007199254740993],"hidden":{"type":"thinking","text":"private"}}`, Mode: "tool"}, 200)
	if !tool.Equal || tool.Count != 1 || !strings.Contains(tool.Masked, `["public",9007199254740993]`) {
		t.Fatalf("%+v", tool)
	}
	stream := simulate(t, previewRequest{Text: "private", Mode: "stream", ChunkSize: 3}, 200)
	if stream.Equal || stream.Chunks != 2 || stream.Restored != "public" {
		t.Fatalf("%+v", stream)
	}
	plain := simulate(t, previewRequest{Text: "public"}, 200)
	if !plain.Equal || plain.Restored != "public" || plain.Count != 0 {
		t.Fatal(plain)
	}
	simulate(t, previewRequest{Text: "no json", Mode: "tool"}, 400)
	simulate(t, previewRequest{Text: "private", Mode: "stream"}, 400)
	simulate(t, previewRequest{Text: strings.Repeat("a", maxSampleBytes+1)}, 413)
	simulate(t, previewRequest{Text: strings.Repeat("a", maxPreviewChunks+1), Mode: "stream", ChunkSize: 1}, 413)
	if got := currentStatistics(); got.ActiveRequests != 0 || got.Hits != 0 || got.MaskOperations != 0 || got.UnmaskOperations != 0 {
		t.Fatal(got)
	}
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"a", strings.Repeat("x", 10000)}}})
	simulate(t, previewRequest{Text: strings.Repeat("a", 1000)}, 413)
}

func TestLoadStatusDraftAndExplicitReload(t *testing.T) {
	setTestConfig(t, defaultPluginConfig())
	dir := t.TempDir()
	path := filepath.Join(dir, "a.json")
	put := func(body string) {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	put(`{"alpha":"old"}`)
	if err := os.WriteFile(filepath.Join(dir, "b.json"), []byte(`{"alpha":"shadow","beta":"b"}`), 0600); err != nil {
		t.Fatal(err)
	}
	configureForTest(t, pluginConfig{ConfigPath: dir})
	initial := getMapping(t)
	if !initial.Status.InSync || initial.Status.Active != (mappingCounts{3, 2, 1}) || initial.Status.LoadedAt == 0 {
		t.Fatalf("%+v", initial.Status)
	}
	draft := `{"alpha":"draft"}`
	req := previewRequest{Text: "alpha beta", File: "a.json", Revision: initial.Revision, Content: &draft}
	preview := simulate(t, req, 200)
	if preview.Masked != "draft b" || preview.Hits[0].File != "a.json" || preview.Hits[1].File != "b.json" {
		t.Fatalf("%+v", preview)
	}
	if getMapping(t).Revision != initial.Revision {
		t.Fatal("preview changed mapping revision")
	}
	put(`{"alpha":"new","gamma":"g"}`)
	simulate(t, req, 409)
	stale := getMapping(t)
	if stale.Status.InSync || stale.Status.Disk == nil || stale.Status.Disk.Effective != 3 || stale.Status.Active.Effective != 2 || !strings.Contains(*stale.Content, "old") {
		t.Fatalf("%+v", stale)
	}
	if r := postMappingChange(t, mappingChange{Action: "reload", Revision: initial.Revision}); r.StatusCode != 409 {
		t.Fatal(r)
	}
	if r := postMappingChange(t, mappingChange{Action: "reload", Revision: stale.Revision}); r.StatusCode != 200 {
		t.Fatal(string(r.Body))
	}
	if !getMapping(t).Status.InSync || simulate(t, previewRequest{Text: "alpha"}, 200).Masked != "new" {
		t.Fatal("failed to publish")
	}
	put("{")
	invalid := getMapping(t)
	if !invalid.Status.Invalid || invalid.Status.InSync {
		t.Fatal(invalid.Status)
	}
	if r := postMappingChange(t, mappingChange{Action: "reload", Revision: invalid.Revision}); r.StatusCode != 409 {
		t.Fatal(r)
	}
	lock, err := lockMappingDirectory(dir)
	if err != nil || lock == nil {
		t.Fatal("lock directory", err)
	}
	draft = `{"alpha":"locked"}`
	req.Revision = invalid.Revision
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	reply := callManagementMethod(t, "POST", managementPreviewPath, raw)
	var failure managementErrorDocument
	if reply.StatusCode != 409 || json.Unmarshal(reply.Body, &failure) != nil || failure.Error.Code != "mapping_busy" {
		t.Fatalf("locked preview = %d %s", reply.StatusCode, reply.Body)
	}
	lock.close()
	if simulate(t, previewRequest{Text: "alpha"}, 200).Masked != "new" {
		t.Fatal("broken file replaced live rules")
	}
}

func TestHitStatisticsArePerOccurrenceAndReplaySafe(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"alpha", "mapped"}, {"unused", "new"}}, mappingSources: map[string]string{"alpha": "a.json", "unused": "a.json"}})
	req := requestForRules{ID: "s", Model: "example", Protocol: "openai", Body: `{"messages":[{"role":"user","content":"alpha alpha"},{"role":"assistant","tool_calls":[{"function":{"arguments":"{\"msg\":\"alpha\"}"}}]},{"role":"tool","content":"alpha"}]}`}
	for range 2 {
		callScopedRequest(t, req)
	}
	overview := currentStatistics()
	if overview.MaskOperations != 1 || overview.Hits != 4 {
		t.Fatal(overview)
	}
	reply := callManagementMethod(t, "GET", managementStatsPath+"?view=details&file=a.json", nil)
	var details usageDetails
	if err := json.Unmarshal(reply.Body, &details); err != nil {
		t.Fatal(err)
	}
	if details.Models["example"] != 4 || details.Protocols["openai"] != 4 || details.Fields["text"] != 2 || details.Fields["arguments"] != 1 || details.Fields["result"] != 1 ||
		len(details.Files) != 1 || details.Files[0].Used != 1 || details.Files[0].Hits != 4 || details.Total != 2 || len(details.Terms) != 2 || details.Terms[0].Hits != 4 || details.Terms[1].Hits != 0 {
		t.Fatalf("%+v", details)
	}
}
