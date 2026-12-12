package main

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"strings"
	"unicode"
)

// sameMappingSources keeps a rules-only reload from hiding moved source files.
func sameMappingSources(a, b map[string]string) bool {
	return maps.Equal(a, b)
}

// maxMappingWarnings bounds the management response. The count is still
// reported so the UI can say how many entries were omitted.
const maxMappingWarnings = 100

// mappingWarning describes a mapping whose request or upstream value can be
// misread by a shell or another downstream text format. It never carries the
// full tokens: the editor already shows them to the authenticated operator.
type mappingWarning struct {
	File            string   `json:"file,omitempty"`
	RequestPreview  string   `json:"request_preview"`
	UpstreamPreview string   `json:"upstream_preview"`
	RequestRisks    []string `json:"request_risks,omitempty"`
	UpstreamRisks   []string `json:"upstream_risks,omitempty"`
}

// tokenRisks classifies characters that commonly become syntax when a token is
// pasted into a shell, a URL, or another interpreter. It is advisory: quoting
// rules differ per tool, so a clean token is not a guarantee and a flagged
// token is not necessarily broken.
func tokenRisks(value string) []string {
	var shell, quoting, control, unicodeRisk bool
	for _, r := range value {
		switch r {
		case '$', '`', '&', ';', '|', '<', '>', '(', ')', '{', '}', '[', ']', '*', '?', '!', '~', '#', ' ':
			shell = true
		case '\n', '\r', '\t':
			shell = true
			control = true
		case '\'', '"', '\\':
			quoting = true
		default:
			if r < 0x20 || r == 0x7f {
				control = true
			}
		}
		if r > 0x7f && !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			unicodeRisk = true
		}
		if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || unicode.Is(unicode.Cf, r) {
			unicodeRisk = true
		}
	}

	risks := make([]string, 0, 4)
	if shell {
		risks = append(risks, "shell")
	}
	if quoting {
		risks = append(risks, "quoting")
	}
	if control {
		risks = append(risks, "control")
	}
	if unicodeRisk {
		risks = append(risks, "unicode")
	}
	return risks
}

// previewToken keeps enough of a value to locate it in the editor without
// echoing a long secret through the warnings API.
func previewToken(value string) string {
	runes := []rune(value)
	switch {
	case len(runes) == 0:
		return ""
	case len(runes) <= 2:
		return "…"
	case len(runes) <= 6:
		return string(runes[:1]) + "…" + string(runes[len(runes)-1:])
	default:
		return string(runes[:3]) + "…" + string(runes[len(runes)-2:])
	}
}

func mappingWarningFor(request, upstream, file string) (mappingWarning, bool) {
	requestRisks := tokenRisks(request)
	upstreamRisks := tokenRisks(upstream)
	if len(requestRisks) == 0 && len(upstreamRisks) == 0 {
		return mappingWarning{}, false
	}
	return mappingWarning{
		File:            file,
		RequestPreview:  previewToken(request),
		UpstreamPreview: previewToken(upstream),
		RequestRisks:    requestRisks,
		UpstreamRisks:   upstreamRisks,
	}, true
}

// warningsForCompiled inspects the effective mappings, including filename
// prefixes and priority overrides that only exist after merging.
func warningsForCompiled(cfg *compiledConfig) ([]mappingWarning, int, bool) {
	if cfg == nil || cfg.rules == nil {
		return nil, 0, false
	}
	var warnings []mappingWarning
	total := 0
	for _, rule := range cfg.rules.rules {
		file := ""
		if cfg.mappingSources != nil {
			file = cfg.mappingSources[rule.request]
		}
		warning, risky := mappingWarningFor(rule.request, rule.upstream, file)
		if !risky {
			continue
		}
		total++
		if len(warnings) < maxMappingWarnings {
			warnings = append(warnings, warning)
		}
	}
	return warnings, total, total > len(warnings)
}

// warningsForReplacements inspects one file before merge-time prefixes and
// priority overrides are applied.
func warningsForReplacements(rules []replacementRule, file string) ([]mappingWarning, int, bool) {
	var warnings []mappingWarning
	total := 0
	for _, rule := range rules {
		warning, risky := mappingWarningFor(rule.Request, rule.Upstream, file)
		if !risky {
			continue
		}
		total++
		if len(warnings) < maxMappingWarnings {
			warnings = append(warnings, warning)
		}
	}
	return warnings, total, total > len(warnings)
}

// safeMappingPrefix replaces characters that would leak shell or URL syntax
// when a filename prefix is prepended to a shared upstream value. Letters and
// digits from any script are kept so localized filenames remain readable.
func safeMappingPrefix(file string) string {
	base := strings.ToUpper(strings.TrimSuffix(file, ".json"))
	var prefix strings.Builder
	prefix.Grow(len(base))
	underscore := false
	for _, r := range base {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			prefix.WriteRune(r)
			underscore = false
			continue
		}
		if !underscore {
			prefix.WriteByte('_')
			underscore = true
		}
	}
	value := strings.Trim(prefix.String(), "_")
	if value == "" {
		return "MAPPING"
	}
	return value
}

// mappingPrefixHash keeps two filenames that sanitize to the same prefix from
// colliding. The full duplicate check still rejects any remaining ambiguity.
func mappingPrefixHash(file string) string {
	sum := sha256.Sum256([]byte(file))
	return strings.ToUpper(hex.EncodeToString(sum[:3]))
}
