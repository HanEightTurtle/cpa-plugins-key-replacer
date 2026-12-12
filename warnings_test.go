package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestTokenRisks(t *testing.T) {
	cases := []struct {
		value string
		want  []string
	}{
		{"Breeze2429", nil},
		{"a-b_c", nil},
		{"$ecret", []string{"shell"}},
		{"a&b", []string{"shell"}},
		{"a`b", []string{"shell"}},
		{"a b", []string{"shell"}},
		{"a'b", []string{"quoting"}},
		{"a\"b", []string{"quoting"}},
		{"a\\b", []string{"quoting"}},
		{"a\nb", []string{"shell", "control"}},
		{"中文", nil},
		{"中文，标点", []string{"unicode"}},
		{"a\u200bb", []string{"unicode"}},
		{"a\u0301", []string{"unicode"}},
	}
	for _, tc := range cases {
		if got := tokenRisks(tc.value); !slices.Equal(got, tc.want) {
			t.Errorf("tokenRisks(%q) = %v, want %v", tc.value, got, tc.want)
		}
	}
}

func TestPreviewTokenDoesNotEchoTheWholeValue(t *testing.T) {
	if got := previewToken(""); got != "" {
		t.Errorf("previewToken(empty) = %q", got)
	}
	if got := previewToken("ab"); got != "…" {
		t.Errorf("previewToken(short) = %q", got)
	}
	if got := previewToken("abc"); got != "a…c" {
		t.Errorf("previewToken(three) = %q", got)
	}
	value := "CANARY_LEFT_$vUmaPTQcBbkz"
	got := previewToken(value)
	if got == value || strings.Contains(got, "PTQc") {
		t.Errorf("previewToken leaked the value: %q", got)
	}
	if !strings.HasPrefix(got, "CAN") || !strings.HasSuffix(got, "kz") {
		t.Errorf("previewToken = %q, want a stable prefix/suffix preview", got)
	}
}

func TestSafeMappingPrefix(t *testing.T) {
	cases := map[string]string{
		"example.json":     "EXAMPLE",
		"工具 名$.json":       "工具_名",
		"a-b.json":         "A_B",
		"a__b.json":        "A_B",
		"---.json":         "MAPPING",
		"quote'\"\\$.json": "QUOTE",
	}
	for name, want := range cases {
		if got := safeMappingPrefix(name); got != want {
			t.Errorf("safeMappingPrefix(%q) = %q, want %q", name, got, want)
		}
	}
	if got := safeMappingPrefix("a b.json"); got != "A_B" {
		t.Fatalf("safeMappingPrefix collision fixture = %q", got)
	}
	if got := safeMappingPrefix("a_b.json"); got != "A_B" {
		t.Fatalf("safeMappingPrefix collision fixture = %q", got)
	}
}

func TestMergeMappingPrefixSanitizesAndDisambiguates(t *testing.T) {
	names := []string{"a b.json", "a_b.json"}
	rules, sources, err := mergeMappingFilesWithSources(t.TempDir(), names, func(name string) ([]replacementRule, error) {
		return []replacementRule{{Request: "key-" + name, Upstream: "shared"}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rules) != 2 {
		t.Fatalf("merged %d rules, want 2", len(rules))
	}
	for _, name := range names {
		if sources["key-"+name] != name {
			t.Errorf("source for %q = %q, want %q", "key-"+name, sources["key-"+name], name)
		}
	}
	first, second := rules[0].Upstream, rules[1].Upstream
	if first == second {
		t.Fatalf("sanitized prefixes collided: %q", first)
	}
	for _, upstream := range []string{first, second} {
		if !strings.HasPrefix(upstream, "A_B_") {
			t.Errorf("upstream %q does not use the sanitized prefix", upstream)
		}
		if strings.ContainsAny(upstream, " $&`'\"\\") {
			t.Errorf("upstream %q still contains shell syntax", upstream)
		}
	}
}

func TestWarningsForCompiledCapsAndCounts(t *testing.T) {
	rules := make([]compiledRule, 0, maxMappingWarnings+5)
	for i := 0; i < maxMappingWarnings+5; i++ {
		rules = append(rules, compiledRule{request: fmt.Sprintf("key%d$", i), upstream: fmt.Sprintf("value%d", i)})
	}
	cfg := compiledConfig{rules: newMatcher(rules)}
	warnings, total, truncated := warningsForCompiled(&cfg)
	if total != len(rules) {
		t.Fatalf("warning total = %d, want %d", total, len(rules))
	}
	if len(warnings) != maxMappingWarnings {
		t.Fatalf("warnings = %d, want the %d-entry cap", len(warnings), maxMappingWarnings)
	}
	if !truncated {
		t.Fatal("warnings should report truncation")
	}
}

func TestManagementWarningsForFileAndMerged(t *testing.T) {
	setTestConfig(t, defaultPluginConfig())
	dir := t.TempDir()
	payload, errMarshal := json.Marshal(map[string]string{
		originalRiskyKey(): "Breeze2429",
		"plain":            "safe",
	})
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	if err := os.WriteFile(filepath.Join(dir, "risky.json"), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	configureForTest(t, pluginConfig{ConfigPath: dir})

	selected := getMapping(t, "risky.json")
	if selected.WarningCount != 1 || len(selected.Warnings) != 1 {
		t.Fatalf("selected warnings = %+v (count %d), want one", selected.Warnings, selected.WarningCount)
	}
	warning := selected.Warnings[0]
	if warning.File != "risky.json" {
		t.Errorf("warning file = %q", warning.File)
	}
	if !slices.Contains(warning.RequestRisks, "shell") || !slices.Contains(warning.RequestRisks, "quoting") {
		t.Errorf("request risks = %v, want shell and quoting", warning.RequestRisks)
	}
	if len(warning.UpstreamRisks) != 0 {
		t.Errorf("upstream risks = %v, want none", warning.UpstreamRisks)
	}
	original := originalRiskyKey()
	if warning.RequestPreview == original || len([]rune(warning.RequestPreview)) >= len([]rune(original)) {
		t.Error("warning echoed the full request value")
	}

	merged := getMapping(t)
	if merged.WarningCount != 1 || len(merged.Warnings) != 1 {
		t.Fatalf("merged warnings = %+v (count %d), want one", merged.Warnings, merged.WarningCount)
	}
	if merged.Warnings[0].File != "risky.json" {
		t.Errorf("merged warning file = %q, want risky.json", merged.Warnings[0].File)
	}
}

func originalRiskyKey() string {
	return "CANARY$&`'\"\\"
}

func TestMergedWarningNamesTheWinningFile(t *testing.T) {
	setTestConfig(t, defaultPluginConfig())
	dir := t.TempDir()
	for name, content := range map[string]string{
		"a.json": `{"CANARY$": "one"}`,
		"b.json": `{"CANARY$": "two"}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	configureForTest(t, pluginConfig{ConfigPath: dir})

	merged := getMapping(t)
	if merged.WarningCount != 1 || len(merged.Warnings) != 1 {
		t.Fatalf("merged warnings = %+v (count %d), want one", merged.Warnings, merged.WarningCount)
	}
	if merged.Warnings[0].File != "a.json" {
		t.Errorf("merged warning file = %q, want the winning file a.json", merged.Warnings[0].File)
	}
	if content := mappingContent(merged); !strings.Contains(content, `"CANARY$": "one"`) {
		t.Errorf("merged content = %q, want a.json's value", content)
	}
}
