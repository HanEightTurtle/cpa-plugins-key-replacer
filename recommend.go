package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	managementRecommendPath     = "/v0/management/" + pluginID + "/recommend"
	maxRecommendationItems      = 500
	maxRecommendationValueBytes = 4096
	maxRecommendationAttempts   = 32
)

type recommendationItem struct {
	Value string `json:"value"`
	Nonce uint64 `json:"nonce,omitempty"`
}

type recommendationRequest struct {
	File      string               `json:"file,omitempty"`
	Overwrite bool                 `json:"overwrite,omitempty"`
	Items     []recommendationItem `json:"items"`
}

type recommendationConflict struct {
	Kind    string `json:"kind"`
	File    string `json:"file,omitempty"`
	Request string `json:"request,omitempty"`
	Message string `json:"message"`
}

type recommendationResult struct {
	Request       string                   `json:"request"`
	Upstream      string                   `json:"upstream,omitempty"`
	RequestRisks  []string                 `json:"request_risks,omitempty"`
	UpstreamRisks []string                 `json:"upstream_risks,omitempty"`
	Conflicts     []recommendationConflict `json:"conflicts,omitempty"`
	Error         string                   `json:"error,omitempty"`
}

type recommendationDocument struct {
	Items []recommendationResult `json:"items"`
}

// generateReplacement keeps the token length and every non-alphanumeric byte
// exactly where it was. ASCII letters and digits rotate within their class, so
// case and the shell-relevant shape of the value are preserved.
func generateReplacement(value string, nonce uint64) (string, error) {
	if value == "" {
		return "", fmt.Errorf("value must not be empty")
	}
	if len(value) > maxRecommendationValueBytes {
		return "", fmt.Errorf("value exceeds the %d byte recommendation limit", maxRecommendationValueBytes)
	}
	if !utf8.ValidString(value) {
		return "", fmt.Errorf("value must be valid UTF-8")
	}
	if strings.ContainsRune(value, '\x00') {
		return "", fmt.Errorf("value must not contain NUL")
	}
	for _, r := range value {
		if r > 0x7f {
			return "", fmt.Errorf("only ASCII values are supported")
		}
	}

	seed := sha256.Sum256([]byte(value + "\x00" + strconv.FormatUint(nonce, 10)))
	state := binary.BigEndian.Uint64(seed[:8])
	var out strings.Builder
	out.Grow(len(value))
	changed := false
	for index := 0; index < len(value); index++ {
		char := value[index]
		switch {
		case char >= 'A' && char <= 'Z':
			state = scramble(state)
			out.WriteByte('A' + (char-'A'+1+byte(state%25))%26)
			changed = true
		case char >= 'a' && char <= 'z':
			state = scramble(state)
			out.WriteByte('a' + (char-'a'+1+byte(state%25))%26)
			changed = true
		case char >= '0' && char <= '9':
			state = scramble(state)
			out.WriteByte('0' + (char-'0'+1+byte(state%9))%10)
			changed = true
		default:
			out.WriteByte(char)
		}
	}
	if !changed {
		return "", fmt.Errorf("value has no ASCII letters or digits to replace")
	}
	return out.String(), nil
}

func scramble(state uint64) uint64 {
	state ^= state << 13
	state ^= state >> 7
	state ^= state << 17
	return state
}

func recommendMappings(cfg *compiledConfig, request recommendationRequest) (recommendationDocument, error) {
	if len(request.Items) == 0 {
		return recommendationDocument{}, fmt.Errorf("items must not be empty")
	}
	if len(request.Items) > maxRecommendationItems {
		return recommendationDocument{}, fmt.Errorf("at most %d items can be recommended at once", maxRecommendationItems)
	}

	type existingMapping struct {
		counterpart string
		file        string
	}
	requests := make(map[string]existingMapping)
	upstreams := make(map[string]existingMapping)
	if cfg != nil && cfg.rules != nil {
		for _, rule := range cfg.rules.rules {
			file := ""
			if cfg.mappingSources != nil {
				file = cfg.mappingSources[rule.request]
			}
			requests[rule.request] = existingMapping{counterpart: rule.upstream, file: file}
			upstreams[rule.upstream] = existingMapping{counterpart: rule.request, file: file}
		}
	}

	document := recommendationDocument{Items: make([]recommendationResult, 0, len(request.Items))}
	seenRequests := make(map[string]int)
	seenUpstreams := make(map[string]int)
	for index, item := range request.Items {
		result := recommendationResult{
			Request:      item.Value,
			RequestRisks: tokenRisks(item.Value),
		}
		if prior, exists := seenRequests[item.Value]; exists {
			result.Conflicts = append(result.Conflicts, recommendationConflict{
				Kind:    "request_duplicate",
				Message: fmt.Sprintf("与批次第 %d 条重复", prior+1),
			})
		} else {
			seenRequests[item.Value] = index
		}

		var candidate string
		var err error
		for attempt := 0; attempt < maxRecommendationAttempts; attempt++ {
			candidate, err = generateReplacement(item.Value, item.Nonce+uint64(attempt))
			if err != nil {
				break
			}
			if _, exists := seenUpstreams[candidate]; exists {
				continue
			}
			if _, exists := upstreams[candidate]; exists {
				continue
			}
			break
		}
		if err != nil {
			result.Error = err.Error()
			document.Items = append(document.Items, result)
			continue
		}

		result.Upstream = candidate
		result.UpstreamRisks = tokenRisks(candidate)
		seenUpstreams[candidate] = index

		if existing, exists := requests[item.Value]; exists && !request.Overwrite {
			result.Conflicts = append(result.Conflicts, recommendationConflict{
				Kind:    "request_exists",
				File:    existing.file,
				Message: fmt.Sprintf("已存在，当前替换值为 %s", previewToken(existing.counterpart)),
			})
		}
		if existing, exists := upstreams[candidate]; exists {
			if !(request.Overwrite && request.File != "" && existing.file == request.File) {
				result.Conflicts = append(result.Conflicts, recommendationConflict{
					Kind:    "upstream_exists",
					File:    existing.file,
					Request: existing.counterpart,
					Message: "替换值已被其他映射使用；合并时会加文件名前缀或报错",
				})
			}
		}
		if existing, exists := requests[candidate]; exists && candidate != item.Value {
			result.Conflicts = append(result.Conflicts, recommendationConflict{
				Kind:    "cross_side",
				File:    existing.file,
				Request: candidate,
				Message: "替换值等于另一个原词，还原可能产生歧义",
			})
		}
		if existing, exists := upstreams[item.Value]; exists && existing.counterpart != item.Value {
			result.Conflicts = append(result.Conflicts, recommendationConflict{
				Kind:    "cross_side",
				File:    existing.file,
				Request: existing.counterpart,
				Message: "原词等于另一个映射的替换值，还原可能产生歧义",
			})
		}
		document.Items = append(document.Items, result)
	}
	for index := range document.Items {
		item := &document.Items[index]
		if item.Upstream == "" {
			continue
		}
		if prior, exists := seenRequests[item.Upstream]; exists && prior != index {
			item.Conflicts = append(item.Conflicts, recommendationConflict{
				Kind:    "cross_side",
				Message: "替换值等于批次内另一个原词，还原可能产生歧义",
			})
		}
		if prior, exists := seenUpstreams[item.Request]; exists && prior != index {
			item.Conflicts = append(item.Conflicts, recommendationConflict{
				Kind:    "cross_side",
				Message: "原词等于批次内另一个推荐值，还原可能产生歧义",
			})
		}
	}
	return document, nil
}

func handleRecommendation(raw []byte) ([]byte, error) {
	var request recommendationRequest
	if err := json.Unmarshal(raw, &request); err != nil {
		return okEnvelope(managementErrorResponse(http.StatusBadRequest, "invalid_request", err.Error()))
	}
	document, err := recommendMappings(state.config.Load(), request)
	if err != nil {
		return okEnvelope(managementErrorResponse(http.StatusBadRequest, "invalid_request", err.Error()))
	}
	return okEnvelope(managementJSONResponse(http.StatusOK, document))
}
