package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestGenerateReplacementPreservesShape(t *testing.T) {
	value := "Abc-123$&"
	got, err := generateReplacement(value, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(value) {
		t.Fatalf("length = %d, want %d (%q)", len(got), len(value), got)
	}
	if got == value {
		t.Fatalf("replacement equals the input: %q", got)
	}
	for index := 0; index < len(value); index++ {
		original, replaced := value[index], got[index]
		switch {
		case original >= 'A' && original <= 'Z':
			if replaced < 'A' || replaced > 'Z' || replaced == original {
				t.Errorf("position %d: %q did not rotate to another uppercase letter", index, replaced)
			}
		case original >= 'a' && original <= 'z':
			if replaced < 'a' || replaced > 'z' || replaced == original {
				t.Errorf("position %d: %q did not rotate to another lowercase letter", index, replaced)
			}
		case original >= '0' && original <= '9':
			if replaced < '0' || replaced > '9' || replaced == original {
				t.Errorf("position %d: %q did not rotate to another digit", index, replaced)
			}
		default:
			if replaced != original {
				t.Errorf("position %d: special byte %q changed to %q", index, original, replaced)
			}
		}
	}
	again, err := generateReplacement(value, 0)
	if err != nil || again != got {
		t.Fatalf("generation is not deterministic: %q / %q (%v)", got, again, err)
	}
	other, err := generateReplacement(value, 1)
	if err != nil || other == got {
		t.Fatalf("nonce did not change the replacement: %q / %q (%v)", got, other, err)
	}
}

func TestGenerateReplacementRejectsUnsupportedValues(t *testing.T) {
	for name, value := range map[string]string{
		"empty":      "",
		"chinese":    "中文",
		"nul":        "a\x00b",
		"too long":   strings.Repeat("a", maxRecommendationValueBytes+1),
		"no letters": "---$&",
	} {
		if _, err := generateReplacement(value, 0); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestRecommendMappingsReportsExistingRequest(t *testing.T) {
	cfg, err := (compiledConfig{}).withMappings(
		[]replacementRule{{Request: "secret$", Upstream: "alias"}},
		map[string]string{"secret$": "a.json"},
	)
	if err != nil {
		t.Fatal(err)
	}
	document, err := recommendMappings(&cfg, recommendationRequest{
		Items: []recommendationItem{{Value: "secret$"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(document.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(document.Items))
	}
	item := document.Items[0]
	if item.Error != "" || item.Upstream == "" {
		t.Fatalf("unexpected recommendation: %+v", item)
	}
	var found bool
	for _, conflict := range item.Conflicts {
		if conflict.Kind == "request_exists" && conflict.File == "a.json" {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing request_exists conflict: %+v", item.Conflicts)
	}
}

func TestRecommendMappingsKeepsBatchUpstreamsUnique(t *testing.T) {
	cfg := compiledConfig{}
	document, err := recommendMappings(&cfg, recommendationRequest{
		Items: []recommendationItem{{Value: "AAAA"}, {Value: "AAAA"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(document.Items) != 2 {
		t.Fatalf("items = %d, want 2", len(document.Items))
	}
	if document.Items[0].Upstream == document.Items[1].Upstream {
		t.Fatalf("batch generated duplicate upstreams: %q", document.Items[0].Upstream)
	}
	for _, item := range document.Items {
		for _, conflict := range item.Conflicts {
			if conflict.Kind == "upstream_exists" {
				t.Fatalf("unexpected upstream conflict after retry: %+v", conflict)
			}
		}
	}
}

func TestManagementRecommendEndpoint(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{Request: "secret$", Upstream: "alias"}}})
	body, errMarshal := json.Marshal(recommendationRequest{
		Items: []recommendationItem{{Value: "secret$"}, {Value: "中文"}},
	})
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	response := callManagementMethod(t, http.MethodPost, managementRecommendPath, body)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("recommend status = %d: %s", response.StatusCode, response.Body)
	}
	var document recommendationDocument
	if err := json.Unmarshal(response.Body, &document); err != nil {
		t.Fatal(err)
	}
	if len(document.Items) != 2 {
		t.Fatalf("items = %d, want 2", len(document.Items))
	}
	if document.Items[0].Upstream == "" || document.Items[0].Error != "" {
		t.Fatalf("first item = %+v", document.Items[0])
	}
	if !containsString(document.Items[0].RequestRisks, "shell") {
		t.Errorf("request risks = %v, want shell", document.Items[0].RequestRisks)
	}
	if document.Items[1].Error == "" {
		t.Errorf("non-ASCII item should be rejected: %+v", document.Items[1])
	}

	empty := callManagementMethod(t, http.MethodPost, managementRecommendPath, []byte(`{"items":[]}`))
	if empty.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty recommend status = %d, want 400", empty.StatusCode)
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func TestGenerateReplacementNeverKeepsAnAlphanumericInPlace(t *testing.T) {
	for _, value := range []string{"A", "Z", "a", "z", "0", "9", "AZaz09", "-A-", "$0$"} {
		for nonce := uint64(0); nonce < 64; nonce++ {
			got, err := generateReplacement(value, nonce)
			if err != nil {
				t.Fatalf("generateReplacement(%q, %d): %v", value, nonce, err)
			}
			for index := 0; index < len(value); index++ {
				if value[index] >= 'A' && value[index] <= 'Z' ||
					value[index] >= 'a' && value[index] <= 'z' ||
					value[index] >= '0' && value[index] <= '9' {
					if got[index] == value[index] {
						t.Fatalf("generateReplacement(%q, %d) kept position %d (%q)", value, nonce, index, value[index])
					}
				}
			}
		}
	}
}
