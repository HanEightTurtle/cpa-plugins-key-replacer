package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	maxSampleBytes      = 64 << 10
	maxPreviewExpansion = 256 << 10
	maxPreviewHits      = 100
	maxPreviewChunks    = 4096
)

var errPreviewUnavailable = errors.New("mapping directory unavailable")

type previewRequest struct {
	Text      string  `json:"text"`
	Mode      string  `json:"mode"`
	ChunkSize int     `json:"chunk_size"`
	File      string  `json:"file"`
	Revision  string  `json:"revision"`
	Content   *string `json:"content"`
}

type previewHit struct {
	Request     string `json:"request"`
	Upstream    string `json:"upstream"`
	File        string `json:"file"`
	InputStart  int    `json:"input_start"`
	OutputStart int    `json:"output_start"`
}

type previewResult struct {
	Masked   string       `json:"masked"`
	Restored string       `json:"restored"`
	Equal    bool         `json:"equal"`
	Hits     []previewHit `json:"hits"`
	Count    int          `json:"count"`
	Chunks   int          `json:"chunks,omitempty"`
}

// Drafts are merged under the same directory lock and revision check as saves.
// A pending journal belongs to the regular editor, never to a dry run.
func draftPreviewConfig(req previewRequest) (*compiledConfig, error) {
	configFileMu.Lock()
	defer configFileMu.Unlock()
	cfg := state.config.Load()
	lock, err := lockMappingDirectory(cfg.configPath)
	if err != nil {
		if errors.Is(err, errMappingLockBusy) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %v", errPreviewUnavailable, err)
	}
	if lock == nil {
		return nil, mappingDirectoryMissing(cfg.configPath)
	}
	defer lock.close()
	if _, err := os.Lstat(filepath.Join(cfg.configPath, mappingPendingFilename)); err == nil {
		return nil, errMappingFileChanged
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: %v", errPreviewUnavailable, err)
	}
	snapshot, err := readMappingEditorSnapshot(cfg.configPath, lock)
	if err != nil {
		if errors.Is(err, errMappingFileChanged) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %v", errPreviewUnavailable, err)
	}
	if req.Revision == "" || req.Revision != snapshot.revision(cfg) {
		return nil, errMappingFileChanged
	}
	version, ok := snapshot.versions[req.File]
	if !ok || version.info.Size() > maxMappingFileSize || snapshot.totalBytes()-version.info.Size()+int64(len(*req.Content)) > maxTotalMappingBytes {
		return nil, errMappingFileChanged
	}
	rules, sources, err := snapshot.merge(snapshot.priority, req.File, "", []byte(*req.Content))
	if err != nil {
		return nil, err
	}
	draft, err := cfg.withMappings(rules, sources)
	return &draft, err
}

func handlePreview(raw []byte) pluginapi.ManagementResponse {
	oversized := func() pluginapi.ManagementResponse {
		return managementErrorResponse(http.StatusRequestEntityTooLarge, "preview_too_large", "模拟内容或分块数超限，请缩短样例或增大分块。")
	}
	if len(raw) > maxManagementBodyBytes {
		return oversized()
	}
	var req previewRequest
	if json.Unmarshal(raw, &req) != nil || req.Text == "" || (req.Mode != "" && req.Mode != "text" && req.Mode != "tool" && req.Mode != "stream") ||
		(req.Mode == "stream" && (req.ChunkSize < 1 || req.ChunkSize > maxSampleBytes)) {
		return managementErrorResponse(http.StatusBadRequest, "invalid_sample", "请提供测试内容和有效的模拟模式及分块大小。")
	}
	if len(req.Text) > maxSampleBytes || req.Content != nil && len(*req.Content) > maxMappingFileSize {
		return oversized()
	}
	cfg := state.config.Load()
	if req.Content != nil {
		var err error
		cfg, err = draftPreviewConfig(req)
		if errors.Is(err, errMappingFileChanged) {
			return managementErrorResponse(http.StatusConflict, "config_changed", "文件已变化，请刷新映射后重试。")
		}
		if errors.Is(err, errMappingLockBusy) {
			return managementErrorResponse(http.StatusConflict, "mapping_busy", err.Error())
		}
		if errors.Is(err, errPreviewUnavailable) || errors.Is(err, os.ErrNotExist) {
			return managementErrorResponse(http.StatusConflict, "config_unavailable", err.Error())
		}
		if err != nil {
			return managementErrorResponse(http.StatusBadRequest, "invalid_config", "草稿与目录合并校验失败，请检查 JSON 和映射冲突。")
		}
	}

	result := previewResult{Hits: []previewHit{}}
	remaining := maxPreviewExpansion
	reverse := make(map[string]compiledRule)
	observe := func(rule compiledRule, start, output, emitted int) bool {
		remaining -= len(rule.upstream) - emitted
		return remaining >= 0
	}
	mask := func(value string) string {
		if remaining < 0 {
			return value
		}
		out, _ := cfg.rules.scanDelta("", value, nil, false, &deltaObserver{accept: func(rule compiledRule, start, output, emitted int) bool {
			if !observe(rule, start, output, emitted) {
				return false
			}
			result.Count++
			if len(result.Hits) < maxPreviewHits {
				if req.Mode == "tool" {
					start, output = -1, -1
				}
				result.Hits = append(result.Hits, previewHit{rule.request, rule.upstream, cfg.mappingSources[rule.request], start, output})
			}
			reverse[rule.request] = compiledRule{rule.upstream, rule.request}
			return true
		}})
		return out
	}
	if req.Mode == "tool" {
		var ok bool
		result.Masked, ok = transformToolJSON(req.Text, mask)
		if !ok {
			return managementErrorResponse(http.StatusBadRequest, "invalid_tool_json", "工具参数必须是有效的 JSON 对象或数组。")
		}
	} else {
		result.Masked = mask(req.Text)
	}
	if remaining < 0 {
		return oversized()
	}
	matched := make([]compiledRule, 0, len(reverse))
	for _, rule := range reverse {
		matched = append(matched, rule)
	}
	restore := newMatcher(matched)
	undo := func(value string) string {
		if remaining < 0 {
			return value
		}
		out, _ := restore.scanDelta("", value, nil, false, &deltaObserver{accept: observe})
		return out
	}
	switch req.Mode {
	case "tool":
		result.Restored, _ = transformToolJSON(result.Masked, undo)
		// Ignore JSON formatting changes but keep numbers exact.
		decode := func(doc string) any {
			var v any
			d := json.NewDecoder(bytes.NewBufferString(doc))
			d.UseNumber()
			_ = d.Decode(&v)
			return v
		}
		result.Equal = reflect.DeepEqual(decode(req.Text), decode(result.Restored))
	case "stream":
		var out strings.Builder
		var prior string
		text := []rune(result.Masked)
		for len(text) > 0 {
			result.Chunks++
			if result.Chunks > maxPreviewChunks {
				return oversized()
			}
			n := min(req.ChunkSize, len(text))
			part, tail := restore.scanDelta(prior, string(text[:n]), nil, true, &deltaObserver{accept: observe})
			if remaining < 0 {
				return oversized()
			}
			prior = tail
			if len(prior) > maxDeltaTailBytes {
				prior = ""
			}
			out.WriteString(part)
			text = text[n:]
		}
		result.Restored = out.String()
	default:
		result.Restored = undo(result.Masked)
	}
	if remaining < 0 {
		return oversized()
	}
	if req.Mode != "tool" {
		result.Equal = req.Text == result.Restored
	}
	return managementJSONResponse(http.StatusOK, result)
}
