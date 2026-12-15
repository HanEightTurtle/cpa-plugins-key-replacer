package main

import (
	"encoding/json"
	"io"
	"strings"
)

// toolFields visits only the data a tool consumes or returns. Names, call IDs,
// schemas, signatures and media envelopes stay with the protocol that owns them.
type toolFields struct {
	target string
	text   func(string) string
	result func(string) string
	calls  bool
}

func (f toolFields) history(root map[string]any, protocol string) bool {
	changed := false
	switch protocol {
	case protocolOpenAIResponses:
		eachObject(root["input"], func(_ int, item map[string]any) {
			changed = f.responsesItem(item) || changed
		})
	case protocolOpenAIChat:
		eachObject(root["messages"], func(_ int, msg map[string]any) {
			if isChatToolResult(msg) {
				changed = f.resultContent(msg, "content", roleUser) || changed
			} else if f.calls && msg["role"] == "assistant" {
				changed = f.chatCalls(msg) || changed
			}
		})
	case protocolClaude:
		eachObject(root["messages"], func(_ int, msg map[string]any) {
			eachObject(msg["content"], func(_ int, block map[string]any) {
				changed = f.claudeBlock(block) || changed
			})
		})
	case protocolGemini:
		eachObject(root["contents"], func(_ int, content map[string]any) {
			eachObject(content["parts"], func(_ int, part map[string]any) {
				changed = f.geminiPart(part) || changed
				if f.calls {
					fn := geminiFunction(part, "functionCall", "function_call")
					_, parts := geminiPartialArgs(fn)
					changed = transformGeminiStrings(parts, f.text) || changed
				}
			})
		})
	case protocolInteractions:
		changed = f.interactions(root["input"])
	}
	return changed
}

func isChatToolResult(msg map[string]any) bool {
	return msg["role"] == "tool" || msg["role"] == "function"
}

func transformChatMessage(msg map[string]any, role, target string, transform func(string) string) bool {
	changed := transformContentField(msg, "content", role, target, transform)
	for _, key := range []string{"refusal", "reasoning_content", "reasoning"} {
		changed = transformStringField(msg, key, role, target, transform) || changed
	}
	return changed
}

func (f toolFields) resultText(text string) string {
	transform := f.result
	if transform == nil {
		transform = f.text
	}
	if jsonText, ok := transformToolJSON(text, transform); ok {
		return jsonText
	}
	return transform(text)
}

func (f toolFields) resultContent(obj map[string]any, field, role string) bool {
	return transformContentField(obj, field, role, f.target, f.resultText)
}

func transformDataField(obj map[string]any, key string, transform func(string) string) bool {
	value, changed := transformToolJSONValue(obj[key], transform)
	if changed {
		obj[key] = value
	}
	return changed
}

// Chat and Responses encode arguments as a JSON string. Native Claude, Gemini
// and Interactions supply an object. Never interpret malformed arguments as text.
func transformArgumentField(obj map[string]any, field string, transform func(string) string) bool {
	switch value := obj[field].(type) {
	case string:
		out, _ := transformToolJSON(value, transform)
		if out != value {
			obj[field] = out
			return true
		}
	case map[string]any, []any:
		return transformDataField(obj, field, transform)
	}
	return false
}

func (f toolFields) chatCalls(msg map[string]any) bool {
	legacy, _ := asMap(msg["function_call"])
	changed := transformArgumentField(legacy, "arguments", f.text)
	eachObject(msg["tool_calls"], func(_ int, call map[string]any) {
		fn, _ := asMap(call["function"])
		changed = transformArgumentField(fn, "arguments", f.text) || changed
		custom, _ := asMap(call["custom"])
		changed = transformStringField(custom, "input", roleAssistant, "all", f.text) || changed
	})
	return changed
}

func (f toolFields) claudeBlock(block map[string]any) bool {
	switch block["type"] {
	case "tool_use", "server_tool_use", "mcp_tool_use":
		return f.calls && transformArgumentField(block, "input", f.text)
	case "tool_result", "mcp_tool_result":
		return f.resultContent(block, "content", roleUser)
	default:
		return false
	}
}

func geminiFunction(part map[string]any, camel, snake string) map[string]any {
	if obj, ok := asMap(part[camel]); ok {
		return obj
	}
	obj, _ := asMap(part[snake])
	return obj
}

func (f toolFields) geminiPart(part map[string]any) bool {
	fn := geminiFunction(part, "functionCall", "function_call")
	changed := f.calls && transformArgumentField(fn, "args", f.text)
	result := geminiFunction(part, "functionResponse", "function_response")
	if roleMatches(f.target, roleUser) {
		changed = transformDataField(result, "response", f.resultText) || changed
	}
	return changed
}

func (f toolFields) responsesItem(item map[string]any) bool {
	switch item["type"] {
	case "function_call":
		return f.calls && transformArgumentField(item, "arguments", f.text)
	case "custom_tool_call":
		return f.calls && transformStringField(item, "input", roleAssistant, "all", f.text)
	case "function_call_output", "custom_tool_call_output", "local_shell_call_output":
		return f.resultContent(item, "output", roleUser)
	case "mcp_call":
		changed := f.calls && transformArgumentField(item, "arguments", f.text)
		return f.resultContent(item, "output", roleUser) || changed
	case "local_shell_call":
		if !f.calls {
			return false
		}
		action, _ := asMap(item["action"])
		changed := transformDataField(action, "command", f.text)
		for _, key := range []string{"working_directory", "user"} {
			changed = transformStringField(action, key, roleAssistant, "all", f.text) || changed
		}
		env, _ := asMap(action["env"])
		for key := range env {
			changed = transformStringField(env, key, roleAssistant, "all", f.text) || changed
		}
		return changed
	case "shell_call":
		action, _ := asMap(item["action"])
		return f.calls && transformDataField(action, "commands", f.text)
	case "shell_call_output":
		changed := false
		eachObject(item["output"], func(_ int, output map[string]any) {
			for _, field := range []string{"stdout", "stderr"} {
				changed = transformStringField(output, field, roleUser, f.target, f.resultText) || changed
			}
		})
		return changed
	}
	return false
}

func (f toolFields) interactions(value any) bool {
	changed := false
	switch step := value.(type) {
	case []any:
		for _, item := range step {
			changed = f.interactions(item) || changed
		}
	case map[string]any:
		switch step["type"] {
		case "function_call":
			return f.calls && transformArgumentField(step, "arguments", f.text)
		case "function_result":
			if roleMatches(f.target, roleUser) {
				if text, ok := step["result"].(string); ok {
					updated := f.resultText(text)
					step["result"] = updated
					return updated != text
				}
				return transformDataField(step, "result", f.resultText)
			}
		case nil, "", "interaction", "user_input", "model_output", "message", "user", "assistant":
			for _, field := range []string{"steps", "content", "parts"} {
				changed = f.interactions(step[field]) || changed
			}
		}
	}
	return changed
}

func transformToolJSON(text string, transform func(string) string) (string, bool) {
	doc := strings.TrimSpace(text)
	if doc == "" || doc[0] != '{' && doc[0] != '[' {
		return text, false
	}
	decoder := json.NewDecoder(strings.NewReader(doc))
	decoder.UseNumber()
	var value, trailing any
	if decoder.Decode(&value) != nil || decoder.Decode(&trailing) != io.EOF {
		return text, false
	}
	updated, changed := transformToolJSONValue(value, transform)
	if changed {
		var out strings.Builder
		encoder := json.NewEncoder(&out)
		encoder.SetEscapeHTML(false)
		if encoder.Encode(updated) == nil {
			return strings.TrimSuffix(out.String(), "\n"), true
		}
	}
	return text, true
}

func transformToolJSONValue(value any, transform func(string) string) (any, bool) {
	changed := false
	switch value := value.(type) {
	case string:
		updated := transform(value)
		return updated, updated != value
	case []any:
		for i, element := range value {
			if updated, ok := transformToolJSONValue(element, transform); ok {
				value[i] = updated
				changed = true
			}
		}
	case map[string]any:
		if opaqueToolObject(value) {
			return value, false
		}
		for key, element := range value {
			if protectedToolKey(key) {
				continue
			}
			if updated, ok := transformToolJSONValue(element, transform); ok {
				value[key] = updated
				changed = true
			}
		}
	}
	return value, changed
}

// Embedded media and signed content are opaque even when returned alongside
// ordinary business values in a structured tool result.
func opaqueToolObject(object map[string]any) bool {
	switch stringValue(object["type"]) {
	case "image", "input_image", "image_url", "audio", "input_audio", "video", "file", "input_file", "document", "thinking", "redacted_thinking":
		return true
	}
	return false
}

func protectedToolKey(key string) bool {
	switch key {
	case "id", "type", "call_id", "tool_use_id", "signature", "thoughtSignature", "thought_signature", "encrypted_content",
		"inlineData", "inline_data", "fileData", "file_data":
		return true
	}
	return false
}
