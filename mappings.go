package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	defaultMappingDirectory = "/CLIProxyAPI/data/keyword-replacer"
	mappingOrderFilename    = ".order"

	// The plugin runs inside the CPA process, so the mapping directory needs
	// explicit ceilings. Without them one oversized file can exhaust the proxy.
	maxMappingFiles      = 64
	maxTotalMappingBytes = 32 << 20
	maxMappings          = 200000
)

func mappingDirectory(path string) string {
	if path := strings.TrimSpace(path); path != "" {
		return path
	}
	return defaultMappingDirectory
}

func validMappingFilename(name string) bool {
	return len(name) <= 255 && name != ".json" && filepath.Ext(name) == ".json" &&
		filepath.IsLocal(name) && !strings.ContainsAny(name, "/\\\x00")
}

func listMappingFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read config_path directory %q: %w", dir, err)
	}
	var names []string
	for _, entry := range entries {
		if entry.Type().IsRegular() && validMappingFilename(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	if len(names) > maxMappingFiles {
		return nil, fmt.Errorf("config_path directory %q holds %d mapping files, the limit is %d", dir, len(names), maxMappingFiles)
	}
	return names, nil
}

func readMappingOrder(dir string) ([]string, mappingFileVersion, error) {
	path := filepath.Join(dir, mappingOrderFilename)
	var order []string
	version, err := readMappingJSON(path, &order)
	if errors.Is(err, os.ErrNotExist) {
		return nil, mappingFileVersion{}, nil
	}
	if err != nil {
		return nil, mappingFileVersion{}, fmt.Errorf("read mapping order %q: %w", path, err)
	}
	if order == nil {
		return nil, mappingFileVersion{}, fmt.Errorf("mapping order %q must contain an array of filenames", path)
	}
	seen := make(map[string]struct{}, len(order))
	for _, name := range order {
		if _, duplicate := seen[name]; duplicate || !validMappingFilename(name) {
			return nil, mappingFileVersion{}, fmt.Errorf("mapping order %q contains an invalid or repeated filename %q", path, name)
		}
		seen[name] = struct{}{}
	}
	return order, version, nil
}

func orderedMappingFiles(names, priority []string) []string {
	if len(priority) == 0 {
		return names
	}
	remaining := make(map[string]struct{}, len(names))
	for _, name := range names {
		remaining[name] = struct{}{}
	}
	ordered := make([]string, 0, len(names))
	for _, name := range priority {
		if _, exists := remaining[name]; exists {
			ordered = append(ordered, name)
			delete(remaining, name)
		}
	}
	for _, name := range names {
		if _, exists := remaining[name]; exists {
			ordered = append(ordered, name)
		}
	}
	return ordered
}

func mergeMappingFiles(dir string, names []string, read func(string) ([]replacementRule, error)) ([]replacementRule, error) {
	mappings, _, err := mergeMappingFilesWithSources(dir, names, read)
	return mappings, err
}

// mergeMappingFilesWithSources also reports which file supplied each effective
// request keyword, so management warnings can name the source file.
func mergeMappingFilesWithSources(dir string, names []string, read func(string) ([]replacementRule, error)) ([]replacementRule, map[string]string, error) {
	type fileMapping struct {
		rule replacementRule
		file string
	}
	var selected []fileMapping
	seenRequests := make(map[string]struct{})
	upstreamCounts := make(map[string]int)
	for _, name := range names {
		path := filepath.Join(dir, name)
		fragment, err := read(name)
		if err != nil {
			return nil, nil, fmt.Errorf("load mapping file %q: %w", path, err)
		}
		for _, rule := range fragment {
			if _, exists := seenRequests[rule.Request]; exists {
				continue
			}
			if err := rule.validate(); err != nil {
				return nil, nil, fmt.Errorf("mapping %q in %q: %w", rule.Request, path, err)
			}
			seenRequests[rule.Request] = struct{}{}
			upstreamCounts[rule.Upstream]++
			selected = append(selected, fileMapping{rule: rule, file: name})
		}
	}

	if len(selected) > maxMappings {
		return nil, nil, fmt.Errorf("config_path directory %q defines %d mappings, the limit is %d", dir, len(selected), maxMappings)
	}

	// A filename becomes part of the upstream value when several files share a
	// replacement. Sanitize it so punctuation cannot leak into what the model
	// sees, and disambiguate sanitized collisions deterministically.
	prefixes := make(map[string]string)
	usedPrefixes := make(map[string]string)
	for _, mapping := range selected {
		if upstreamCounts[mapping.rule.Upstream] <= 1 {
			continue
		}
		if _, exists := prefixes[mapping.file]; exists {
			continue
		}
		prefix := safeMappingPrefix(mapping.file)
		if other, exists := usedPrefixes[prefix]; exists && other != mapping.file {
			prefix += "_" + mappingPrefixHash(mapping.file)
		}
		usedPrefixes[prefix] = mapping.file
		prefixes[mapping.file] = prefix
	}

	mappings := make([]replacementRule, 0, len(selected))
	sources := make(map[string]string, len(selected))
	upstreams := make(map[string]fileMapping, len(selected))
	for _, mapping := range selected {
		rule := mapping.rule
		if upstreamCounts[rule.Upstream] > 1 {
			rule.Upstream = prefixes[mapping.file] + "_" + rule.Upstream
			if err := rule.validate(); err != nil {
				return nil, nil, fmt.Errorf("mapping %q in %q after adding the filename prefix: %w", rule.Request, mapping.file, err)
			}
		}
		if prior, exists := upstreams[rule.Upstream]; exists {
			return nil, nil, fmt.Errorf("upstream keyword %q for %q in %q and %q in %q still makes restoration ambiguous after applying filename prefixes",
				rule.Upstream, prior.rule.Request, prior.file, rule.Request, mapping.file)
		}
		upstreams[rule.Upstream] = mapping
		sources[rule.Request] = mapping.file
		mappings = append(mappings, rule)
	}
	slices.SortFunc(mappings, func(a, b replacementRule) int { return strings.Compare(a.Request, b.Request) })
	return mappings, sources, nil
}

func parseMappingFile(reader io.Reader) ([]replacementRule, error) {
	decoder := json.NewDecoder(reader)
	start, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	if start != json.Delim('{') {
		return nil, fmt.Errorf("expected a JSON object of string-to-string mappings")
	}
	var mappings []replacementRule
	keys := make(map[string]struct{})
	for decoder.More() {
		// Read keys individually to reject repeated keys in the same file.
		key, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		request := key.(string)
		if _, exists := keys[request]; exists {
			return nil, fmt.Errorf("duplicate request keyword %q", request)
		}
		keys[request] = struct{}{}
		var value *string
		if err := decoder.Decode(&value); err != nil {
			return nil, fmt.Errorf("mapping %q: %w", key, err)
		}
		if value == nil {
			return nil, fmt.Errorf("mapping %q must have a string value", key)
		}
		mappings = append(mappings, replacementRule{Request: request, Upstream: *value})
	}
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("expected a single JSON mapping object")
	}
	return mappings, nil
}
