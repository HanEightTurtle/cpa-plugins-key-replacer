package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"syscall"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	managementMappingsPath = "/v0/management/" + pluginID + "/mapping-files"
	managementStatsPath    = "/v0/management/" + pluginID + "/stats"
	managementPreviewPath  = "/v0/management/" + pluginID + "/preview"
	resourceSettingsPath   = "/v0/resource/plugins/" + pluginID + "/settings"
	maxMappingFileSize     = 4 << 20
	// Management writes carry one file plus JSON escaping; keep the envelope
	// bounded well above the per-file limit before anything is parsed.
	maxManagementBodyBytes = 32 << 20
)

//go:embed web/index.html
var managementPage []byte

type nativeManagementRegistration struct {
	Routes    []nativeManagementRoute `json:"routes,omitempty"`
	Resources []nativeResourceRoute   `json:"resources,omitempty"`
}

type nativeManagementRoute struct {
	Method      string
	Path        string
	Menu        string
	Description string
}

type nativeResourceRoute struct {
	Path        string
	Menu        string
	Description string
}

type mappingConfigDocument struct {
	Status            mappingLoadStatus `json:"status"`
	ConfigPath        string            `json:"config_path"`
	File              string            `json:"file"`
	Files             []string          `json:"files"`
	Content           *string           `json:"content"`
	Editable          bool              `json:"editable"`
	Truncated         bool              `json:"truncated,omitempty"`
	Size              int64             `json:"size"`
	Revision          string            `json:"revision"`
	Warnings          []mappingWarning  `json:"warnings,omitempty"`
	WarningCount      int               `json:"warning_count,omitempty"`
	WarningsTruncated bool              `json:"warnings_truncated,omitempty"`
}

type managementErrorDocument struct {
	Error managementErrorBody `json:"error"`
}

type managementErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func registerManagement() ([]byte, error) {
	bridgeBasePath := "/" + pluginID
	routes := []nativeManagementRoute{
		{
			Method:      http.MethodGet,
			Path:        bridgeBasePath + "/mapping-files",
			Description: "List files by priority and read the active mappings or a selected file.",
		},
		{
			Method:      http.MethodPost,
			Path:        bridgeBasePath + "/mapping-files",
			Description: "Manage JSON mapping files and their priority, then hot-reload mappings.",
		},
		{
			Method:      http.MethodGet,
			Path:        bridgeBasePath + "/stats",
			Description: "Read operation counts, usage breakdowns and diagnostics.",
		},
		{
			Method:      http.MethodPost,
			Path:        bridgeBasePath + "/recommend",
			Description: "Preview shape-preserving replacement values for protected strings.",
		},
		{Method: http.MethodPost, Path: bridgeBasePath + "/preview", Description: "Simulate literal substitutions and echo restoration without saving."},
		{Method: http.MethodPost, Path: bridgeBasePath + "/stats/reset", Description: "Clear usage counters and recent hit metadata."},
	}
	return okEnvelope(nativeManagementRegistration{
		Routes: routes,
		Resources: []nativeResourceRoute{
			{
				Path:        "/settings",
				Menu:        "Keyword Replacer",
				Description: "Edit keyword mappings and inspect mask/unmask statistics.",
			},
		},
	})
}

func handleManagement(raw []byte) ([]byte, error) {
	var req pluginapi.ManagementRequest
	if errUnmarshal := json.Unmarshal(raw, &req); errUnmarshal != nil {
		return nil, errUnmarshal
	}

	requestPath := req.Path
	if queryIndex := strings.IndexByte(requestPath, '?'); queryIndex >= 0 {
		requestPath = requestPath[:queryIndex]
	}
	requestPath = strings.TrimRight(requestPath, "/")
	method := strings.ToUpper(strings.TrimSpace(req.Method))

	switch {
	case requestPath == resourceSettingsPath &&
		(method == http.MethodGet || method == http.MethodHead):
		return okEnvelope(managementPageResponse(method == http.MethodHead))
	case requestPath == managementMappingsPath &&
		method == http.MethodGet:
		document, errRead := readMappingConfigDocument(req.Query.Get("file"), req.Query.Get("view") == "list")
		if errors.Is(errRead, errMappingFileMissing) {
			return okEnvelope(managementErrorResponse(http.StatusNotFound, "file_missing", errRead.Error()))
		}
		if errors.Is(errRead, errMappingLockBusy) {
			return okEnvelope(managementErrorResponse(http.StatusConflict, "mapping_busy", errRead.Error()))
		}
		if errRead != nil {
			return okEnvelope(managementErrorResponse(http.StatusConflict, "config_unavailable", errRead.Error()))
		}
		return okEnvelope(managementJSONResponse(http.StatusOK, document))
	case requestPath == managementMappingsPath &&
		method == http.MethodPost:
		if len(req.Body) > maxManagementBodyBytes {
			return okEnvelope(managementErrorResponse(http.StatusRequestEntityTooLarge, "request_too_large",
				fmt.Sprintf("the request body exceeds the %d byte limit", maxManagementBodyBytes)))
		}
		document, errUpdate := updateMappingConfigDocument(req.Body)
		if errUpdate != nil {
			return okEnvelope(managementErrorResponse(errUpdate.status, errUpdate.code, errUpdate.message))
		}
		return okEnvelope(managementJSONResponse(http.StatusOK, document))
	case requestPath == managementStatsPath &&
		method == http.MethodGet:
		if req.Query.Get("view") == "details" {
			cfg := state.config.Load()
			return okEnvelope(managementJSONResponse(http.StatusOK, cfg.usageDetails(req.Query)))
		}
		return okEnvelope(managementJSONResponse(http.StatusOK, currentStatistics()))
	case requestPath == managementStatsPath+"/reset" && method == http.MethodPost:
		var input struct {
			Confirm bool `json:"confirm"`
		}
		if len(req.Body) > 256 || json.Unmarshal(req.Body, &input) != nil || !input.Confirm {
			return okEnvelope(managementErrorResponse(http.StatusBadRequest, "confirmation_required", "请确认清零统计。"))
		}
		if err := state.config.Load().stats.reset(); err != nil {
			return okEnvelope(managementErrorResponse(http.StatusInternalServerError, "stats_write_failed", "统计文件写入失败，已保留原统计。"))
		}
		return okEnvelope(managementJSONResponse(http.StatusOK, currentStatistics()))
	case requestPath == managementPreviewPath && method == http.MethodPost:
		return okEnvelope(handlePreview(req.Body))
	case requestPath == managementRecommendPath &&
		method == http.MethodPost:
		if len(req.Body) > maxManagementBodyBytes {
			return okEnvelope(managementErrorResponse(http.StatusRequestEntityTooLarge, "request_too_large",
				fmt.Sprintf("the request body exceeds the %d byte limit", maxManagementBodyBytes)))
		}
		return handleRecommendation(req.Body)
	default:
		return okEnvelope(managementErrorResponse(http.StatusNotFound, "route_not_found", "management route not found"))
	}
}

func managementPageResponse(head bool) pluginapi.ManagementResponse {
	body := append([]byte(nil), managementPage...)
	if head {
		body = nil
	}
	return pluginapi.ManagementResponse{
		StatusCode: http.StatusOK,
		Headers: http.Header{
			"Cache-Control":           []string{"no-store"},
			"Content-Security-Policy": []string{"default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; base-uri 'none'; form-action 'none'"},
			"Content-Type":            []string{"text/html; charset=utf-8"},
			"X-Content-Type-Options":  []string{"nosniff"},
		},
		Body: body,
	}
}

func managementJSONResponse(status int, value any) pluginapi.ManagementResponse {
	body, errMarshal := json.Marshal(value)
	if errMarshal != nil {
		return managementErrorResponse(http.StatusInternalServerError, "encode_failed", errMarshal.Error())
	}
	body = append(body, '\n')
	return pluginapi.ManagementResponse{
		StatusCode: status,
		Headers: http.Header{
			"Cache-Control":          []string{"no-store"},
			"Content-Type":           []string{"application/json; charset=utf-8"},
			"X-Content-Type-Options": []string{"nosniff"},
		},
		Body: body,
	}
}

func managementErrorResponse(status int, code, message string) pluginapi.ManagementResponse {
	return managementJSONResponse(status, managementErrorDocument{
		Error: managementErrorBody{Code: code, Message: message},
	})
}

type mappingUpdateError struct {
	status  int
	code    string
	message string
}

type mappingChange struct {
	Action   string   `json:"action"`
	File     string   `json:"file"`
	NewName  string   `json:"new_name,omitempty"`
	Content  *string  `json:"content,omitempty"`
	Order    []string `json:"order,omitempty"`
	Revision string   `json:"revision"`
}

func updateMappingConfigDocument(raw []byte) (mappingConfigDocument, *mappingUpdateError) {
	var change mappingChange
	if err := json.Unmarshal(raw, &change); err != nil {
		return mappingConfigDocument{}, &mappingUpdateError{http.StatusBadRequest, "invalid_request", err.Error()}
	}
	if change.Revision == "" {
		return mappingConfigDocument{}, &mappingUpdateError{http.StatusPreconditionRequired, "revision_required", "read the mapping directory and supply its revision"}
	}
	switch change.Action {
	case "create", "update", "rename", "delete", "reorder", "reload":
	default:
		return mappingConfigDocument{}, &mappingUpdateError{http.StatusBadRequest, "invalid_action", "unknown mapping action"}
	}
	if (change.Action != "reorder" && change.Action != "reload" && !validMappingFilename(change.File)) || (change.Action == "rename" && !validMappingFilename(change.NewName)) {
		return mappingConfigDocument{}, &mappingUpdateError{http.StatusBadRequest, "invalid_filename", "use a filename ending in .json, without directory separators"}
	}

	configFileMu.Lock()
	defer configFileMu.Unlock()

	cfg := state.config.Load()
	lock, err := lockMappingDirectory(cfg.configPath)
	if err != nil {
		if state.mappingDir.present && errors.Is(err, os.ErrNotExist) {
			err = mappingDirectoryMissing(cfg.configPath)
		}
		if errors.Is(err, errMappingLockBusy) {
			return mappingConfigDocument{}, &mappingUpdateError{http.StatusConflict, "mapping_busy", err.Error()}
		}
		return mappingConfigDocument{}, &mappingUpdateError{http.StatusConflict, "config_unavailable", err.Error()}
	}
	defer lock.close()
	snapshot, cfg, err := currentMappingEditorSnapshot(cfg, lock)
	if err != nil {
		return mappingConfigDocument{}, &mappingUpdateError{
			http.StatusConflict, "config_unavailable", err.Error(),
		}
	}
	if change.Revision != snapshot.revision(cfg) {
		return mappingConfigDocument{}, &mappingUpdateError{
			http.StatusConflict, "config_changed", errMappingFileChanged.Error(),
		}
	}
	if change.Action == "reload" {
		cfg, err = snapshot.publish(cfg)
		if err != nil {
			return mappingConfigDocument{}, &mappingUpdateError{http.StatusConflict, "reload_failed", err.Error()}
		}
		document, err := snapshot.document(cfg, "", false)
		if err != nil {
			return mappingConfigDocument{}, &mappingUpdateError{http.StatusConflict, "config_changed", err.Error()}
		}
		return document, nil
	}

	versions := snapshot.versions
	priority := slices.Clone(snapshot.priority)
	selected := change.File
	version, exists := versions[change.File]
	if change.Action != "create" && change.Action != "reorder" && !exists {
		return mappingConfigDocument{}, &mappingUpdateError{http.StatusNotFound, "file_missing", "the mapping file no longer exists"}
	}
	var content []byte
	var replaced, original string
	switch change.Action {
	case "create", "update":
		if change.Action == "create" && exists {
			return mappingConfigDocument{}, &mappingUpdateError{http.StatusConflict, "file_exists", errMappingFileExists.Error()}
		}
		content = []byte("{}\n")
		if change.Content != nil {
			content = []byte(*change.Content)
		} else if change.Action == "update" {
			return mappingConfigDocument{}, &mappingUpdateError{http.StatusBadRequest, "empty_config", "supply the mapping file's JSON content"}
		}
		if len(content) > maxMappingFileSize {
			return mappingConfigDocument{}, &mappingUpdateError{http.StatusRequestEntityTooLarge, "config_too_large", fmt.Sprintf("file exceeds the %d byte editor limit", maxMappingFileSize)}
		}
		if len(bytes.TrimSpace(content)) == 0 {
			return mappingConfigDocument{}, &mappingUpdateError{http.StatusBadRequest, "empty_config", "supply the mapping file's JSON content"}
		}
		if len(content) < maxMappingFileSize && content[len(content)-1] != '\n' {
			content = append(content, '\n')
		}
		if change.Action == "update" && version.info.Size() > maxMappingFileSize {
			return mappingConfigDocument{}, &mappingUpdateError{http.StatusConflict, "file_not_editable", "the on-disk file exceeds the editor limit"}
		}
		if change.Action == "create" && len(versions) >= maxMappingFiles {
			return mappingConfigDocument{}, &mappingUpdateError{http.StatusConflict, "too_many_files",
				fmt.Sprintf("the mapping directory already holds %d files, the limit is %d", len(versions), maxMappingFiles)}
		}
		projected := snapshot.totalBytes()
		if change.Action == "update" {
			projected -= version.info.Size()
		}
		if projected+int64(len(content)) > maxTotalMappingBytes {
			return mappingConfigDocument{}, &mappingUpdateError{http.StatusRequestEntityTooLarge, "config_too_large",
				fmt.Sprintf("the mapping directory would exceed %d bytes", maxTotalMappingBytes)}
		}
		replaced = change.File
		if change.Action == "create" {
			priority = append(priority, change.File)
		}
	case "rename":
		if _, exists := versions[change.NewName]; exists {
			return mappingConfigDocument{}, &mappingUpdateError{http.StatusConflict, "file_exists", errMappingFileExists.Error()}
		}
		replaced, original = change.NewName, change.File
		priority[slices.Index(priority, change.File)] = change.NewName
		selected = change.NewName
	case "delete":
		index := slices.Index(priority, change.File)
		priority = slices.Delete(priority, index, index+1)
		selected = ""
	case "reorder":
		if !slices.Equal(slices.Sorted(slices.Values(change.Order)), slices.Sorted(maps.Keys(versions))) {
			return mappingConfigDocument{}, &mappingUpdateError{http.StatusBadRequest, "invalid_order", "order must list each mapping file exactly once"}
		}
		if selected != "" && !exists {
			return mappingConfigDocument{}, &mappingUpdateError{http.StatusNotFound, "file_missing", errMappingFileMissing.Error()}
		}
		priority = change.Order
	}
	if _, _, err := snapshot.merge(priority, replaced, original, content); err != nil {
		if errors.Is(err, errMappingFileChanged) {
			return mappingConfigDocument{}, &mappingUpdateError{http.StatusConflict, "config_changed", err.Error()}
		}
		return mappingConfigDocument{}, &mappingUpdateError{http.StatusBadRequest, "invalid_config", err.Error()}
	}
	if lock == nil && change.Action == "create" {
		lock, err = createMappingDirectory(snapshot.dir)
		if lock != nil {
			defer lock.close()
			snapshot.dirInfo = lock.info
		}
	}
	if err == nil {
		err = snapshot.commit(change, content, priority)
	}
	if state.mappingDir.present {
		if _, statErr := os.Stat(snapshot.dir); errors.Is(statErr, os.ErrNotExist) {
			return mappingConfigDocument{}, &mappingUpdateError{http.StatusConflict, "config_unavailable", mappingDirectoryMissing(snapshot.dir).Error()}
		}
	}
	if errors.Is(err, errMappingFileChanged) {
		return mappingConfigDocument{}, &mappingUpdateError{http.StatusConflict, "config_changed", err.Error()}
	}
	if errors.Is(err, errMappingFileExists) {
		return mappingConfigDocument{}, &mappingUpdateError{http.StatusConflict, "file_exists", err.Error()}
	}
	if err != nil {
		return mappingConfigDocument{}, mappingWriteError(change.Action, err)
	}

	// Compile the committed disk state, including any external changes that
	// recovery preserved. Use the same snapshot for publication and the response.
	snapshot, err = readMappingEditorSnapshot(cfg.configPath, lock)
	if err == nil {
		cfg, err = snapshot.publish(cfg)
	}
	if err != nil {
		return mappingConfigDocument{}, &mappingUpdateError{http.StatusConflict, "config_unavailable", err.Error()}
	}
	if snapshot.pending != nil && !snapshot.pending.applied {
		return mappingConfigDocument{}, &mappingUpdateError{http.StatusConflict, "config_changed", errMappingFileChanged.Error()}
	}
	document, err := snapshot.document(cfg, selected, false)
	if err != nil {
		return mappingConfigDocument{}, &mappingUpdateError{http.StatusConflict, "config_changed", err.Error()}
	}
	return document, nil
}

// mappingWriteError classifies filesystem failures the operator can fix without
// leaking container paths or temporary file names into the response.
func mappingWriteError(action string, err error) *mappingUpdateError {
	switch {
	case errors.Is(err, os.ErrPermission):
		return &mappingUpdateError{http.StatusConflict, "permission_denied", action + " mapping file: permission denied"}
	case errors.Is(err, syscall.ENOSPC):
		return &mappingUpdateError{http.StatusRequestEntityTooLarge, "no_space", action + " mapping file: no space left on device"}
	case errors.Is(err, syscall.ENAMETOOLONG):
		return &mappingUpdateError{http.StatusBadRequest, "invalid_filename", "the mapping filename is too long for this filesystem"}
	default:
		return &mappingUpdateError{http.StatusInternalServerError, "write_failed", action + " mapping file failed"}
	}
}
