package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func usageFixture(t *testing.T) string {
	t.Helper()
	setTestConfig(t, defaultPluginConfig())
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "first.json"), []byte(`{"test-private":"test-public"}`), 0600); err != nil {
		t.Fatal(err)
	}
	configureForTest(t, pluginConfig{ConfigPath: dir})
	s := state.config.Load().stats
	t.Cleanup(func() { _ = s.flush() })
	return dir
}

func TestUsageFlushRestartAndReset(t *testing.T) {
	dir := usageFixture(t)
	cfg := state.config.Load()
	callRequestInterceptor(t, "should-not-persist", `{"input":"test-private test-private"}`)
	if err := cfg.stats.flush(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, usageFilename)
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"should-not-persist", "test-private", "test-public", "first.json", "recent"} {
		if bytes.Contains(body, []byte(secret)) {
			t.Fatalf("leaked %s", secret)
		}
	}
	if doc := getMapping(t); !doc.Status.InSync || len(doc.Files) != 1 {
		t.Fatal("stats counted as mappings")
	}
	restarted := newUsageStats()
	restarted.attach(dir)
	if restarted.data.Hits != 2 || restarted.data.MaskOperations != 1 || len(restarted.recent) != 0 || restarted.failed {
		t.Fatal("lost aggregate data or persisted recent hits")
	}
	restarted.note("tool_limit")
	cfg.stats.note("stream_gap")
	if err := restarted.flush(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.stats.flush(); err != nil {
		t.Fatal(err)
	}
	archive, err := readUsageArchive(dir)
	if err != nil || archive.Data.Hits != 2 || archive.Data.Diagnostics["tool_limit"] != 1 || archive.Data.Diagnostics["stream_gap"] != 1 {
		t.Fatalf("merge: %+v %v", archive, err)
	}
	restarted.note("prefix_conflict")
	for _, body := range []string{"{}", `{"confirm":false}`} {
		if result := callManagementMethod(t, "POST", managementStatsPath+"/reset", []byte(body)); result.StatusCode != 400 {
			t.Fatal(result)
		}
	}
	if result := callManagementMethod(t, "POST", managementStatsPath+"/reset", []byte(`{"confirm":true}`)); result.StatusCode != 200 {
		t.Fatal(string(result.Body))
	}
	if err := restarted.flush(); err != nil {
		t.Fatal(err)
	}
	archive, err = readUsageArchive(dir)
	if err != nil || archive.Data.Hits != 0 || len(archive.Data.Diagnostics) != 0 || len(cfg.stats.recent) != 0 || currentStatistics().MaskOperations != 0 {
		t.Fatal("reset lost to stale writer", err)
	}
	if got := callResponseInterceptor(t, "should-not-persist", `{"output_text":"test-public"}`); !bytes.Contains(got.Body, []byte("test-private")) {
		t.Fatal("reset interrupted active request")
	}
	cliproxyPluginShutdown()
	archive, err = readUsageArchive(dir)
	if err != nil || archive.Data.UnmaskOperations != 1 {
		t.Fatal("shutdown did not flush", err)
	}
}

func TestUsageCorruptionIsNonFatal(t *testing.T) {
	setTestConfig(t, defaultPluginConfig())
	dir := t.TempDir()
	path := filepath.Join(dir, usageFilename)
	if err := os.WriteFile(path, []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "abc.json"), []byte(`{"private":"public"}`), 0600); err != nil {
		t.Fatal(err)
	}
	configureForTest(t, pluginConfig{ConfigPath: dir})
	if currentStatistics().Storage != "error" {
		t.Fatal("expected warning")
	}
	req := callRequestInterceptor(t, "active", `{"input":"private"}`)
	if !bytes.Contains(req.Body, []byte("public")) {
		t.Fatal("corrupt stats broke mask")
	}
	s := state.config.Load().stats
	if err := s.flush(); err == nil {
		t.Fatal("overwrote broken archive")
	}
	if currentStatistics().Hits != 1 {
		t.Fatal("failed save lost counters")
	}
	if err := s.reset(); err != nil {
		t.Fatal(err)
	}
	if currentStatistics().Storage != "ready" {
		t.Fatal("explicit reset failed to recover")
	}
}

func TestUsageDiagnosticsAndRecentBound(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"private", "public"}}})
	for i := 0; i <= maxRecentHits; i++ {
		id := fmt.Sprint("secret-id-", i)
		callScopedRequest(t, requestForRules{ID: id, Protocol: "openai", Model: fmt.Sprint("m", i), Body: `{"messages":[{"role":"user","content":"private"}]}`})
		if i != maxRecentHits {
			complete(t, id)
		}
	}
	id := fmt.Sprint("secret-id-", maxRecentHits)
	for index, part := range []string{"pub", "lic"} {
		out := responseChunk(t, id, "openai", index, fmt.Sprintf(`{"choices":[{"index":0,"delta":{"content":%q}}]}`, part))
		if out.Body != nil || out.DropChunk {
			t.Fatal("split output must pass through")
		}
	}
	responseChunk(t, id, "openai", 5, "{bad")
	callRequestInterceptor(t, "bad-json", "{")
	result := callManagementMethod(t, "GET", managementStatsPath+"?view=details", nil)
	var details usageDetails
	if err := json.Unmarshal(result.Body, &details); err != nil {
		t.Fatal(err)
	}
	if len(details.Recent) != maxRecentHits || details.Recent[0].Model != "m50" || details.Recent[maxRecentHits-1].Model != "m1" {
		t.Fatalf("unexpected recent length or order: %d", len(details.Recent))
	}
	for _, key := range []string{"prefix_conflict", "stream_gap", "request_parse", "response_parse"} {
		if details.Diagnostics[key] != 1 {
			t.Fatalf("missing %s in %+v", key, details.Diagnostics)
		}
	}
	if bytes.Contains(result.Body, []byte("private")) || bytes.Contains(result.Body, []byte("secret-id")) {
		t.Fatal("history contains original or request ID")
	}
}

func TestConcurrentUsagePersistence(t *testing.T) {
	dir := usageFixture(t)
	cfg := state.config.Load()
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Go(func() {
			for j := 0; j < 100; j++ {
				var hits requestHits
				hits.add("test-private", "text")
				cfg.stats.record(cfg, requestFormat{model: "example", protocol: "openai"}, hits)
				if j%10 == 0 {
					cfg.usageDetails(url.Values{})
					if err := cfg.stats.flush(); err != nil {
						t.Error(err)
					}
				}
			}
		})
	}
	wg.Wait()
	if err := cfg.stats.flush(); err != nil {
		t.Fatal(err)
	}
	stored, err := readUsageArchive(dir)
	if err != nil || stored.Data.Hits != 400 || stored.Data.Words[usageKey("first.json", "test-private")].Hits != 400 {
		t.Fatal("lost concurrent increments", stored, err)
	}
}

func TestUsageResetKeepsIncrementsDuringWrite(t *testing.T) {
	dir := usageFixture(t)
	cfg := state.config.Load()
	s := cfg.stats
	var first requestHits
	first.add("test-private", "text")
	s.record(cfg, requestFormat{model: "before", protocol: "openai"}, first)

	lock, err := lockMappingDirectory(dir)
	if err != nil || lock == nil {
		t.Fatal("lock directory", err)
	}
	resetDone := make(chan error, 1)
	go func() { resetDone <- s.reset() }()
	deadline := time.Now().Add(time.Second)
	for {
		s.mu.Lock()
		detached := s.pending == nil
		s.mu.Unlock()
		if detached {
			break
		}
		if time.Now().After(deadline) {
			lock.close()
			t.Fatal("reset did not detach pending delta")
		}
		time.Sleep(time.Millisecond)
	}
	var during requestHits
	during.add("test-private", "text")
	s.record(cfg, requestFormat{model: "during", protocol: "openai"}, during)
	lock.close()
	if err := <-resetDone; err != nil {
		t.Fatal(err)
	}
	if err := s.flush(); err != nil {
		t.Fatal(err)
	}
	archive, err := readUsageArchive(dir)
	if err != nil || archive.Data.Hits != 1 || archive.Data.Models["during"] != 1 || archive.Data.Models["before"] != 0 {
		t.Fatalf("reset dropped or kept wrong increments: %+v %v", archive.Data, err)
	}
	if got := currentStatistics(); got.MaskOperations != 1 || got.Hits != 1 {
		t.Fatalf("process counters = %+v", got)
	}
	s.mu.Lock()
	recent := append([]recentHit(nil), s.recent...)
	s.mu.Unlock()
	if len(recent) != 1 || recent[0].Model != "during" {
		t.Fatalf("recent hits after reset = %+v", recent)
	}
}

func TestSwitchingMappingDirectoryRetiresStats(t *testing.T) {
	dir := usageFixture(t)
	old := state.config.Load().stats
	callRequestInterceptor(t, "retire", `{"input":"test-private"}`)
	configureForTest(t, pluginConfig{ConfigPath: t.TempDir()})
	if !old.retired || old.timer != nil || old.pending != nil {
		t.Fatalf("old stats not retired cleanly: retired=%t timer=%v pending=%v", old.retired, old.timer, old.pending)
	}
	archive, err := readUsageArchive(dir)
	if err != nil || archive.Data.Hits != 1 {
		t.Fatalf("old stats were not flushed on switch: %+v %v", archive.Data, err)
	}
	old.note("stream_gap")
	old.recordRestore()
	if old.pending != nil || old.timer != nil {
		t.Fatal("retired stats started persistence again")
	}
}
