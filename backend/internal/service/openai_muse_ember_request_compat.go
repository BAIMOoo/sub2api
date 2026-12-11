package service

import (
	"net/url"
	"strings"
)

// Shared with response normalization: these are the only integer-valued
// parameters of the supported Codex tools.
var openAIMuseEmberIntegerToolParams = map[string][]string{
	"exec_command":              {"yield_time_ms", "max_output_tokens"},
	"write_stdin":               {"session_id", "yield_time_ms", "max_output_tokens"},
	"multi_agent_v1.wait_agent": {"timeout_ms"},
}

func isOpenAIMuseEmberModel(requestedModel, upstreamModel string) bool {
	for _, model := range []string{requestedModel, upstreamModel} {
		model = strings.ToLower(strings.TrimSpace(model))
		if i := strings.LastIndexByte(model, '/'); i >= 0 {
			model = model[i+1:]
		}
		if i := strings.IndexByte(model, ':'); i >= 0 {
			model = model[:i]
		}
		if strings.HasPrefix(model, "muse-ember") {
			return true
		}
	}
	return false
}

func isVertexMuseEmberUpstream(model string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "vertex/muse-ember")
}

func isOpenRouterBaseURL(raw string) bool {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u == nil || !strings.EqualFold(u.Scheme, "https") || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") {
		return false
	}
	switch strings.ToLower(u.Host) {
	case "openrouter.ai", "www.openrouter.ai", "openrouter.ai:443", "www.openrouter.ai:443":
		return true
	default:
		return false
	}
}

// namespace is empty for flat names, or the containing namespace for nested
// declarations and response items.
func openAIMuseEmberToolIntegerParams(namespace, name string) []string {
	if namespace != "" {
		if namespace != "multi_agent_v1" || name != "wait_agent" {
			return nil
		}
		name = "multi_agent_v1.wait_agent"
	} else if name == "wait_agent" || name == "multi_agent_v1__wait_agent" {
		name = "multi_agent_v1.wait_agent"
	}
	return openAIMuseEmberIntegerToolParams[name]
}

func applyOpenAIMuseEmberRequestCompat(body map[string]any, policy codexHTTPPolicy, account *Account, compact bool, requestedModel, upstreamModel string) bool {
	if policy.usesFixedExecContract() || account == nil || !account.IsOpenAIApiKey() || compact || !isOpenAIMuseEmberModel(requestedModel, upstreamModel) {
		return false
	}
	changed := normalizeMuseEmberToolSchemas(body)
	if isVertexMuseEmberUpstream(upstreamModel) && minimizeMuseEmberReasoning(body) {
		changed = true
	}
	if isOpenRouterBaseURL(account.GetOpenAIBaseURL()) {
		if stripMuseEmberWebSearch(body) {
			changed = true
		}
		if stripMuseEmberEmptyAllOf(body) {
			changed = true
		}
	}
	return changed
}

const maxMuseEmberSchemaDepth = 64

func stripMuseEmberEmptyAllOf(body map[string]any) bool {
	changed := stripMuseEmberToolListEmptyAllOf(body["tools"], 0)
	if input, ok := body["input"].([]any); ok {
		for _, raw := range input {
			item, ok := raw.(map[string]any)
			if ok && item["type"] == "additional_tools" && stripMuseEmberToolListEmptyAllOf(item["tools"], 0) {
				changed = true
			}
		}
	}
	return changed
}

func stripMuseEmberToolListEmptyAllOf(raw any, depth int) bool {
	if depth > maxMuseEmberSchemaDepth {
		return false
	}
	tools, ok := raw.([]any)
	if !ok {
		return false
	}
	changed := false
	for _, rawTool := range tools {
		tool, ok := rawTool.(map[string]any)
		if !ok {
			continue
		}
		switch tool["type"] {
		case "namespace":
			if stripMuseEmberToolListEmptyAllOf(tool["tools"], depth+1) {
				changed = true
			}
		case "function":
			if stripMuseEmberSchemaEmptyAllOf(tool["parameters"], 0) {
				changed = true
			}
		}
	}
	return changed
}

func stripMuseEmberSchemaEmptyAllOf(raw any, depth int) bool {
	if depth > maxMuseEmberSchemaDepth {
		return false
	}
	schema, ok := raw.(map[string]any)
	if !ok {
		return false
	}
	changed := false
	if allOf, ok := schema["allOf"].([]any); ok && len(allOf) > 0 {
		empty := true
		for _, rawEntry := range allOf {
			entry, ok := rawEntry.(map[string]any)
			if !ok || len(entry) != 0 {
				empty = false
				break
			}
		}
		if empty {
			delete(schema, "allOf")
			changed = true
		}
	}
	for _, key := range []string{"properties", "patternProperties", "$defs", "definitions", "dependentSchemas"} {
		if children, ok := schema[key].(map[string]any); ok {
			for _, child := range children {
				if stripMuseEmberSchemaEmptyAllOf(child, depth+1) {
					changed = true
				}
			}
		}
	}
	for _, key := range []string{"additionalProperties", "items", "additionalItems", "contains", "not", "if", "then", "else", "propertyNames", "contentSchema", "unevaluatedItems", "unevaluatedProperties"} {
		if stripMuseEmberSchemaEmptyAllOf(schema[key], depth+1) {
			changed = true
		}
	}
	for _, key := range []string{"allOf", "anyOf", "oneOf", "prefixItems", "items"} {
		if children, ok := schema[key].([]any); ok {
			for _, child := range children {
				if stripMuseEmberSchemaEmptyAllOf(child, depth+1) {
					changed = true
				}
			}
		}
	}
	return changed
}

func minimizeMuseEmberReasoning(body map[string]any) bool {
	input, ok := body["input"].([]any)
	if !ok {
		return false
	}
	changed := false
	filtered := make([]any, 0, len(input))
	for _, raw := range input {
		item, ok := raw.(map[string]any)
		typ, _ := item["type"].(string)
		if !ok || strings.TrimSpace(typ) != "reasoning" {
			filtered = append(filtered, raw)
			continue
		}
		encrypted, ok := item["encrypted_content"].(string)
		if !ok || strings.TrimSpace(encrypted) == "" {
			changed = true
			continue
		}
		if len(item) != 2 || typ != "reasoning" {
			item = map[string]any{"type": "reasoning", "encrypted_content": encrypted}
			changed = true
		}
		filtered = append(filtered, item)
	}
	if changed {
		body["input"] = filtered
	}
	return changed
}

func normalizeMuseEmberToolSchemas(body map[string]any) bool {
	changed := normalizeMuseEmberToolList(body["tools"], "")
	if input, ok := body["input"].([]any); ok {
		for _, raw := range input {
			item, ok := raw.(map[string]any)
			if ok && item["type"] == "additional_tools" && normalizeMuseEmberToolList(item["tools"], "") {
				changed = true
			}
		}
	}
	return changed
}

func normalizeMuseEmberToolList(raw any, namespace string) bool {
	tools, ok := raw.([]any)
	if !ok {
		return false
	}
	changed := false
	for _, rawTool := range tools {
		tool, ok := rawTool.(map[string]any)
		if !ok {
			continue
		}
		typ, _ := tool["type"].(string)
		name, _ := tool["name"].(string)
		if typ == "namespace" && namespace == "" && name == "multi_agent_v1" {
			if normalizeMuseEmberToolList(tool["tools"], name) {
				changed = true
			}
			continue
		}
		if typ != "function" {
			continue
		}
		toolNamespace := namespace
		if toolNamespace == "" {
			toolNamespace, _ = tool["namespace"].(string)
		}
		params, _ := tool["parameters"].(map[string]any)
		props, _ := params["properties"].(map[string]any)
		for _, param := range openAIMuseEmberToolIntegerParams(toolNamespace, name) {
			property, _ := props[param].(map[string]any)
			switch typ := property["type"].(type) {
			case string:
				if typ == "number" {
					property["type"] = "integer"
					changed = true
				}
			case []any:
				for i, value := range typ {
					if value == "number" {
						typ[i] = "integer"
						changed = true
					}
				}
			}
		}
	}
	return changed
}

func isMuseEmberWebSearchTool(raw any) bool {
	tool, ok := raw.(map[string]any)
	if !ok {
		return false
	}
	typ, _ := tool["type"].(string)
	switch strings.ToLower(strings.TrimSpace(typ)) {
	case "web_search", "web_search_preview", "web_search_preview_2025_03_11":
		return true
	}
	return false
}

func filterMuseEmberWebSearch(raw any) ([]any, bool) {
	tools, ok := raw.([]any)
	if !ok {
		return nil, false
	}
	var filtered []any
	for i, tool := range tools {
		if isMuseEmberWebSearchTool(tool) {
			if filtered == nil {
				filtered = make([]any, 0, len(tools)-1)
				filtered = append(filtered, tools[:i]...)
			}
		} else if filtered != nil {
			filtered = append(filtered, tool)
		}
	}
	return filtered, filtered != nil
}

func stripMuseEmberWebSearch(body map[string]any) bool {
	changed, removed := false, false
	if filtered, ok := filterMuseEmberWebSearch(body["tools"]); ok {
		if len(filtered) == 0 {
			delete(body, "tools")
		} else {
			body["tools"] = filtered
		}
		changed, removed = true, true
	}
	remainingAdditional := false
	if input, ok := body["input"].([]any); ok {
		filteredInput := make([]any, 0, len(input))
		inputChanged := false
		for _, raw := range input {
			item, ok := raw.(map[string]any)
			if ok && item["type"] == "additional_tools" {
				if filtered, stripped := filterMuseEmberWebSearch(item["tools"]); stripped {
					changed, removed = true, true
					if len(filtered) == 0 {
						inputChanged = true
						continue
					}
					item["tools"] = filtered
				}
				if rawTools, exists := item["tools"]; exists {
					tools, ok := rawTools.([]any)
					if !ok || len(tools) > 0 {
						remainingAdditional = true
					}
				}
			}
			filteredInput = append(filteredInput, raw)
		}
		if inputChanged {
			body["input"] = filteredInput
		}
	}
	if choice, ok := body["tool_choice"].(map[string]any); ok {
		if isMuseEmberWebSearchTool(choice) {
			delete(body, "tool_choice")
			changed = true
		} else if choice["type"] == "allowed_tools" {
			if filtered, stripped := filterMuseEmberWebSearch(choice["tools"]); stripped {
				if len(filtered) == 0 {
					delete(body, "tool_choice")
				} else {
					choice["tools"] = filtered
				}
				changed = true
			}
		}
	}
	if removed && !remainingAdditional {
		rawTools, exists := body["tools"]
		tools, ok := rawTools.([]any)
		if !exists || (ok && len(tools) == 0) {
			for _, key := range []string{"tools", "tool_choice", "parallel_tool_calls"} {
				if _, exists := body[key]; exists {
					delete(body, key)
					changed = true
				}
			}
		}
	}
	if include, ok := body["include"].([]any); ok {
		filtered := make([]any, 0, len(include))
		for _, value := range include {
			if value == "web_search_call.action.sources" {
				changed = true
				continue
			}
			filtered = append(filtered, value)
		}
		if len(filtered) != len(include) {
			if len(filtered) == 0 {
				delete(body, "include")
			} else {
				body["include"] = filtered
			}
		}
	}
	return changed
}
