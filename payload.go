package main

import "strings"

const (
	roleSystem    = "system"
	roleUser      = "user"
	roleAssistant = "assistant"
	roleOther     = "other"
)

func transformPayloadText(root map[string]any, protocol, target string, transform func(string) string) bool {
	switch protocol {
	case protocolOpenAIChat:
		return transformMessages(root, protocol, target, transform)
	case protocolOpenAIResponses:
		changed := transformStringField(root, "instructions", roleSystem, target, transform)
		if input, exists := root["input"]; exists {
			updated, inputChanged := transformResponsesInput(input, roleUser, target, transform)
			if inputChanged {
				root["input"] = updated
				changed = true
			}
		}
		return changed
	case protocolClaude:
		changed := transformSystemField(root, "system", target, transform)
		return transformMessages(root, protocol, target, transform) || changed
	case protocolGemini:
		changed := transformSystemInstruction(root, target, transform)
		return transformGeminiContents(root, target, transform) || changed
	case protocolDecisions:
		changed := false
		if value, ok := transformResponsesInput(root["input"], roleUser, target, transform); ok {
			root["input"] = value
			changed = true
		}
		eachObject(root["questions"], func(_ int, q map[string]any) {
			changed = transformStringField(q, "instructions", roleSystem, target, transform) || changed
		})
		return changed
	case protocolInteractions:
		changed := transformSystemField(root, "system_instruction", target, transform)
		if instructionsChanged := transformStringField(root, "instructions", roleSystem, target, transform); instructionsChanged {
			changed = true
		}
		if input, exists := root["input"]; exists {
			updated, inputChanged := transformInteractionsInput(input, roleUser, target, transform)
			if inputChanged {
				root["input"] = updated
				changed = true
			}
		}
		return changed
	default:
		return false
	}
}

func injectPayloadText(root map[string]any, protocol, target, position, separator, text string) bool {
	if protocol == protocolDecisions && target == "system" {
		// Each question has its own prompt. Deduplicate independently.
		changed := false
		eachObject(root["questions"], func(_ int, question map[string]any) {
			if prompt, ok := question["instructions"].(string); ok {
				if updated, inserted := injectString(prompt, position, separator, text); inserted {
					question["instructions"] = updated
					changed = true
				}
			}
		})
		return changed
	}
	if target == "system" && payloadContainsText(root, protocol, target, text) {
		return false
	}
	switch target {
	case "system":
		return injectSystemText(root, protocol, position, separator, text)
	case "last-user":
		return injectLastUserText(root, protocol, position, separator, text)
	default:
		return false
	}
}

func payloadContainsText(root map[string]any, protocol, target, needle string) bool {
	found := false
	check := func(text string) string {
		if strings.Contains(text, needle) {
			found = true
		}
		return text
	}
	if protocol == protocolInteractions && target == "system" {
		transformSystemField(root, "system_instruction", target, check)
	} else {
		transformPayloadText(root, protocol, target, check)
	}
	return found
}

func transformMessages(root map[string]any, protocol, target string, transform func(string) string) bool {
	messages, okMessages := asSlice(root["messages"])
	if !okMessages {
		return false
	}
	changed := false
	for _, rawMessage := range messages {
		message, okMessage := asMap(rawMessage)
		if !okMessage {
			continue
		}
		role := normalizeRole(stringValue(message["role"]), roleOther)
		if protocol == protocolOpenAIChat {
			if isChatToolResult(message) {
				continue
			}
			changed = transformChatMessage(message, role, target, transform) || changed
		} else {
			changed = transformContentField(message, "content", role, target, transform) || changed
		}
	}
	return changed
}

func transformResponsesInput(value any, fallbackRole, target string, transform func(string) string) (any, bool) {
	switch input := value.(type) {
	case string:
		return transformText(input, fallbackRole, target, transform)
	case []any:
		changed := false
		for index, item := range input {
			updated, itemChanged := transformResponsesInput(item, fallbackRole, target, transform)
			if itemChanged {
				input[index] = updated
				changed = true
			}
		}
		return input, changed
	case map[string]any:
		role := normalizeRole(stringValue(input["role"]), fallbackRole)
		itemType := strings.ToLower(strings.TrimSpace(stringValue(input["type"])))
		switch itemType {
		case "reasoning":
			changed := transformContentField(input, "summary", roleAssistant, target, transform)
			return input, transformContentField(input, "content", roleAssistant, target, transform) || changed
		case "", "message", "user_input", "model_output", "input_text", "output_text", "text":
		default:
			return value, false
		}
		if itemType == "model_output" || itemType == "output_text" {
			role = roleAssistant
		}
		changed := false
		if content, exists := input["content"]; exists {
			updated, contentChanged := transformContentValue(content, role, target, transform)
			if contentChanged {
				input["content"] = updated
				changed = true
			}
		}
		if _, exists := input["text"]; exists {
			if transformStringField(input, "text", role, target, transform) {
				changed = true
			}
		}
		return input, changed
	default:
		return value, false
	}
}

func transformGeminiContents(root map[string]any, target string, transform func(string) string) bool {
	contents, okContents := asSlice(root["contents"])
	if !okContents {
		return false
	}
	changed := false
	previousRole := ""
	for _, rawContent := range contents {
		content, okContent := asMap(rawContent)
		if !okContent {
			continue
		}
		role := geminiContentRole(content, previousRole)
		previousRole = role
		parts, exists := content["parts"]
		if !exists {
			continue
		}
		updated, partsChanged := transformContentValue(parts, role, target, transform)
		if partsChanged {
			content["parts"] = updated
			changed = true
		}
	}
	return changed
}

// geminiContentRole follows CPA's Gemini ingress role inference without rewriting
// the original role or inspecting text inside function arguments and results.
func geminiContentRole(content map[string]any, previousRole string) string {
	switch strings.ToLower(strings.TrimSpace(stringValue(content["role"]))) {
	case "model", "assistant":
		return roleAssistant
	case "user", "function", "tool":
		return roleUser
	}
	parts, _ := asSlice(content["parts"])
	hasFunctionResponse := false
	for _, rawPart := range parts {
		part, okPart := asMap(rawPart)
		if !okPart {
			continue
		}
		if geminiFunction(part, "functionCall", "function_call") != nil {
			return roleAssistant
		}
		if geminiFunction(part, "functionResponse", "function_response") != nil {
			hasFunctionResponse = true
		}
	}
	if hasFunctionResponse || previousRole != roleUser {
		return roleUser
	}
	return roleAssistant
}

func transformSystemInstruction(root map[string]any, target string, transform func(string) string) bool {
	changed := false
	for _, key := range []string{"system_instruction", "systemInstruction"} {
		if transformSystemField(root, key, target, transform) {
			changed = true
		}
	}
	return changed
}

func transformSystemField(root map[string]any, key, target string, transform func(string) string) bool {
	value, exists := root[key]
	if !exists {
		return false
	}
	updated, changed := transformSystemValue(value, target, transform)
	if changed {
		root[key] = updated
	}
	return changed
}

func transformSystemValue(value any, target string, transform func(string) string) (any, bool) {
	switch system := value.(type) {
	case string, []any:
		return transformContentValue(system, roleSystem, target, transform)
	case map[string]any:
		changed := false
		if transformStringField(system, "text", roleSystem, target, transform) {
			changed = true
		}
		if parts, exists := system["parts"]; exists {
			updated, partsChanged := transformContentValue(parts, roleSystem, target, transform)
			if partsChanged {
				system["parts"] = updated
				changed = true
			}
		}
		return system, changed
	default:
		return value, false
	}
}

func transformInteractionsInput(value any, fallbackRole, target string, transform func(string) string) (any, bool) {
	switch input := value.(type) {
	case string:
		return transformText(input, fallbackRole, target, transform)
	case []any:
		changed := false
		for index, step := range input {
			updated, stepChanged := transformInteractionsInput(step, fallbackRole, target, transform)
			if stepChanged {
				input[index] = updated
				changed = true
			}
		}
		return input, changed
	case map[string]any:
		role := normalizeRole(stringValue(input["role"]), fallbackRole)
		stepType := strings.ToLower(strings.TrimSpace(stringValue(input["type"])))
		switch stepType {
		case "model_output", "assistant", "thought", "reasoning":
			role = roleAssistant
		case "", "user", "user_input", "message", "text", "input_text", "output_text", "interaction":
		default:
			return value, false
		}
		changed := false
		if steps, exists := input["steps"]; exists {
			updated, stepsChanged := transformInteractionsInput(steps, role, target, transform)
			if stepsChanged {
				input["steps"] = updated
				changed = true
			}
		}
		for _, key := range []string{"content", "parts"} {
			if content, exists := input[key]; exists {
				updated, contentChanged := transformContentValue(content, role, target, transform)
				if contentChanged {
					input[key] = updated
					changed = true
				}
			}
		}
		if transformStringField(input, "text", role, target, transform) {
			changed = true
		}
		return input, changed
	default:
		return value, false
	}
}

func transformContentValue(value any, role, target string, transform func(string) string) (any, bool) {
	switch content := value.(type) {
	case string:
		return transformText(content, role, target, transform)
	case []any:
		changed := false
		for index, part := range content {
			updated, partChanged := transformContentValue(part, role, target, transform)
			if partChanged {
				content[index] = updated
				changed = true
			}
		}
		return content, changed
	case map[string]any:
		switch stringValue(content["type"]) {
		case "refusal":
			return value, transformStringField(content, "refusal", role, target, transform)
		case "", "text", "input_text", "output_text", "summary_text", "reasoning_text":
		default:
			return value, false
		}
		changed := transformStringField(content, "text", role, target, transform)
		if parts, exists := content["parts"]; exists {
			updated, partsChanged := transformContentValue(parts, role, target, transform)
			if partsChanged {
				content["parts"] = updated
				changed = true
			}
		}
		return content, changed
	default:
		return value, false
	}
}

func transformContentField(object map[string]any, key, role, target string, transform func(string) string) bool {
	updated, changed := transformContentValue(object[key], role, target, transform)
	if changed {
		object[key] = updated
	}
	return changed
}

func transformStringField(object map[string]any, key, role, target string, transform func(string) string) bool {
	value, exists := object[key]
	if !exists {
		return false
	}
	text, okText := value.(string)
	if !okText || !roleMatches(target, role) {
		return false
	}
	updated := transform(text)
	if updated == text {
		return false
	}
	object[key] = updated
	return true
}

func transformText(text, role, target string, transform func(string) string) (any, bool) {
	if !roleMatches(target, role) {
		return text, false
	}
	updated := transform(text)
	return updated, updated != text
}

func injectSystemText(root map[string]any, protocol, position, separator, text string) bool {
	switch protocol {
	case protocolOpenAIChat:
		messages, okMessages := asSlice(root["messages"])
		if !okMessages {
			return false
		}
		index := findMessageByRole(messages, roleSystem, position == "append")
		if index < 0 {
			root["messages"] = append([]any{map[string]any{"role": "system", "content": text}}, messages...)
			return true
		}
		message, _ := asMap(messages[index])
		updated, changed := injectContentValue(message["content"], position, separator, text, textPart("text"))
		if changed {
			message["content"] = updated
		}
		return changed
	case protocolOpenAIResponses:
		if _, hasInput := root["input"]; !hasInput {
			return false
		}
		if current, exists := root["instructions"]; exists {
			updated, changed := injectContentValue(current, position, separator, text, textPart("input_text"))
			if changed {
				root["instructions"] = updated
			}
			return changed
		}
		root["instructions"] = text
		return true
	case protocolClaude:
		if _, hasMessages := root["messages"]; !hasMessages {
			return false
		}
		if current, exists := root["system"]; exists {
			updated, changed := injectContentValue(current, position, separator, text, textPart("text"))
			if changed {
				root["system"] = updated
			}
			return changed
		}
		root["system"] = text
		return true
	case protocolGemini:
		if _, exists := root["contents"]; !exists {
			return false
		}
		key := "system_instruction"
		if _, exists := root["systemInstruction"]; exists {
			key = "systemInstruction"
		}
		return injectSystemInstruction(root, key, position, separator, text, map[string]any{"parts": []any{map[string]any{"text": text}}})
	case protocolInteractions:
		if _, exists := root["input"]; !exists {
			return false
		}
		return injectSystemInstruction(root, "system_instruction", position, separator, text, text)
	default:
		return false
	}
}

func injectLastUserText(root map[string]any, protocol, position, separator, text string) bool {
	switch protocol {
	case protocolOpenAIChat:
		return injectLastMessage(root, "messages", position, separator, text, textPart("text"), func() map[string]any {
			return map[string]any{"role": "user", "content": text}
		})
	case protocolClaude:
		return injectLastMessage(root, "messages", position, separator, text, textPart("text"), func() map[string]any {
			return map[string]any{"role": "user", "content": text}
		})
	case protocolOpenAIResponses, protocolDecisions:
		return injectResponsesLastUser(root, position, separator, text)
	case protocolGemini:
		return injectGeminiLastUser(root, position, separator, text)
	case protocolInteractions:
		return injectInteractionsLastUser(root, position, separator, text)
	default:
		return false
	}
}

func injectSystemInstruction(root map[string]any, key, position, separator, text string, defaultValue any) bool {
	current, exists := root[key]
	if !exists {
		root[key] = defaultValue
		return true
	}
	switch system := current.(type) {
	case string:
		root[key] = joinInjected(system, text, position, separator)
		return true
	case map[string]any:
		if existingText, okText := system["text"].(string); okText {
			system["text"] = joinInjected(existingText, text, position, separator)
			return true
		}
		parts, _ := asSlice(system["parts"])
		system["parts"] = insertValue(parts, map[string]any{"text": text}, position)
		return true
	default:
		return false
	}
}

func injectLastMessage(root map[string]any, key, position, separator, text string, part map[string]any, newMessage func() map[string]any) bool {
	messages, okMessages := asSlice(root[key])
	if !okMessages {
		return false
	}
	for index := len(messages) - 1; index >= 0; index-- {
		message, okMessage := asMap(messages[index])
		if !okMessage || normalizeRole(stringValue(message["role"]), roleOther) != roleUser {
			continue
		}
		updated, changed := injectContentValue(message["content"], position, separator, text, part)
		if changed {
			message["content"] = updated
		}
		return changed
	}
	root[key] = append(messages, newMessage())
	return true
}

func injectResponsesLastUser(root map[string]any, position, separator, text string) bool {
	input, exists := root["input"]
	if !exists {
		return false
	}
	switch items := input.(type) {
	case string:
		updated, changed := injectString(items, position, separator, text)
		root["input"] = updated
		return changed
	case []any:
		for index := len(items) - 1; index >= 0; index-- {
			if existing, okText := items[index].(string); okText {
				updated, changed := injectString(existing, position, separator, text)
				items[index] = updated
				return changed
			}
			item, okItem := asMap(items[index])
			if !okItem {
				continue
			}
			switch stringValue(item["type"]) {
			case "input_text", "text":
				existing, ok := item["text"].(string)
				if ok && normalizeRole(stringValue(item["role"]), roleUser) == roleUser {
					updated, changed := injectString(existing, position, separator, text)
					item["text"] = updated
					return changed
				}
				continue
			case "", "message":
			default:
				continue
			}
			if normalizeRole(stringValue(item["role"]), roleOther) != roleUser {
				continue
			}
			updated, changed := injectContentValue(item["content"], position, separator, text, textPart("input_text"))
			if changed {
				item["content"] = updated
			}
			return changed
		}
		root["input"] = append(items, map[string]any{
			"type": "message", "role": "user", "content": []any{textPartWithText("input_text", text)},
		})
		return true
	default:
		return false
	}
}

func injectGeminiLastUser(root map[string]any, position, separator, text string) bool {
	contents, okContents := asSlice(root["contents"])
	if !okContents {
		return false
	}
	previousRole := ""
	var lastUser map[string]any
	for _, rawContent := range contents {
		content, okContent := asMap(rawContent)
		if !okContent {
			continue
		}
		previousRole = geminiContentRole(content, previousRole)
		if previousRole == roleUser {
			lastUser = content
		}
	}
	if lastUser != nil {
		updated, changed := injectContentValue(lastUser["parts"], position, separator, text, map[string]any{"text": ""})
		if changed {
			lastUser["parts"] = updated
		}
		return changed
	}
	root["contents"] = append(contents, map[string]any{"role": "user", "parts": []any{map[string]any{"text": text}}})
	return true
}

func injectInteractionsLastUser(root map[string]any, position, separator, text string) bool {
	input, exists := root["input"]
	if !exists {
		return false
	}
	switch items := input.(type) {
	case string:
		updated, changed := injectString(items, position, separator, text)
		root["input"] = updated
		return changed
	case []any:
		if found, changed := injectInteractionsSlice(items, position, separator, text); found {
			return changed
		}
		root["input"] = append(items, map[string]any{"type": "user_input", "content": []any{textPartWithText("text", text)}})
		return true
	case map[string]any:
		if steps, okSteps := asSlice(items["steps"]); okSteps {
			if found, changed := injectInteractionsSlice(steps, position, separator, text); found {
				return changed
			}
			items["steps"] = append(steps, map[string]any{"type": "user_input", "content": []any{textPartWithText("text", text)}})
			return true
		}
		if interactionUserStep(items) {
			return injectInteractionsStep(items, position, separator, text)
		}
		root["input"] = []any{items, map[string]any{"type": "user_input", "content": []any{textPartWithText("text", text)}}}
		return true
	default:
		return false
	}
}

func injectInteractionsSlice(items []any, position, separator, text string) (found, changed bool) {
	for index := len(items) - 1; index >= 0; index-- {
		if existing, okText := items[index].(string); okText {
			updated, changed := injectString(existing, position, separator, text)
			items[index] = updated
			return true, changed
		}
		item, okItem := asMap(items[index])
		if !okItem || !interactionUserStep(item) {
			continue
		}
		return true, injectInteractionsStep(item, position, separator, text)
	}
	return false, false
}

func injectInteractionsStep(item map[string]any, position, separator, text string) bool {
	if current, exists := item["content"]; exists {
		updated, changed := injectContentValue(current, position, separator, text, textPart("text"))
		if changed {
			item["content"] = updated
		}
		return changed
	}
	if current, okText := item["text"].(string); okText {
		updated, changed := injectString(current, position, separator, text)
		item["text"] = updated
		return changed
	}
	item["content"] = []any{textPartWithText("text", text)}
	return true
}

func injectString(existing, position, separator, text string) (string, bool) {
	if strings.Contains(existing, text) {
		return existing, false
	}
	return joinInjected(existing, text, position, separator), true
}

func injectContentValue(value any, position, separator, text string, part map[string]any) (any, bool) {
	// Check all text parts of this selected message/step, including a part
	// other than the one at the insertion position.
	if _, plain := value.(string); !plain {
		found := false
		transformContentValue(value, roleUser, "all", func(part string) string {
			found = found || strings.Contains(part, text)
			return part
		})
		if found {
			return value, false
		}
	}
	switch content := value.(type) {
	case nil:
		return text, true
	case string:
		return injectString(content, position, separator, text)
	case []any:
		injectedPart := cloneMap(part)
		injectedPart["text"] = text
		return insertValue(content, injectedPart, position), true
	case map[string]any:
		if existingText, okText := content["text"].(string); okText {
			content["text"] = joinInjected(existingText, text, position, separator)
			return content, true
		}
		if parts, okParts := asSlice(content["parts"]); okParts {
			injectedPart := cloneMap(part)
			injectedPart["text"] = text
			content["parts"] = insertValue(parts, injectedPart, position)
			return content, true
		}
		return value, false
	default:
		return value, false
	}
}

func findMessageByRole(messages []any, role string, last bool) int {
	if last {
		for index := len(messages) - 1; index >= 0; index-- {
			message, okMessage := asMap(messages[index])
			if okMessage && normalizeRole(stringValue(message["role"]), roleOther) == role {
				return index
			}
		}
		return -1
	}
	for index, rawMessage := range messages {
		message, okMessage := asMap(rawMessage)
		if okMessage && normalizeRole(stringValue(message["role"]), roleOther) == role {
			return index
		}
	}
	return -1
}

func interactionUserStep(item map[string]any) bool {
	switch strings.ToLower(strings.TrimSpace(stringValue(item["type"]))) {
	case "", "user", "user_input", "message", "text", "input_text":
		return normalizeRole(stringValue(item["role"]), roleUser) == roleUser
	default:
		return false
	}
}

func joinInjected(existing, injected, position, separator string) string {
	if existing == "" {
		return injected
	}
	if position == "prepend" {
		return injected + separator + existing
	}
	return existing + separator + injected
}

func insertValue(values []any, value any, position string) []any {
	if position == "prepend" {
		return append([]any{value}, values...)
	}
	return append(values, value)
}

func textPart(partType string) map[string]any {
	if partType == "" {
		return map[string]any{"text": ""}
	}
	return map[string]any{"type": partType, "text": ""}
}

func textPartWithText(partType, text string) map[string]any {
	part := textPart(partType)
	part["text"] = text
	return part
}

func cloneMap(source map[string]any) map[string]any {
	clone := make(map[string]any, len(source))
	for key, value := range source {
		clone[key] = value
	}
	return clone
}

func normalizeRole(raw, fallback string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "system", "developer":
		return roleSystem
	case "user":
		return roleUser
	case "assistant", "model":
		return roleAssistant
	case "":
		return fallback
	default:
		return roleOther
	}
}

func roleMatches(target, role string) bool {
	return target == "all" || target == role
}

func asMap(value any) (map[string]any, bool) {
	object, okObject := value.(map[string]any)
	return object, okObject
}

func asSlice(value any) ([]any, bool) {
	items, okItems := value.([]any)
	return items, okItems
}

func stringValue(value any) string {
	text, _ := value.(string)
	return text
}
