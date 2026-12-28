package workbuddy

import (
	"bytes"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
)

const messagesToolNameLimit = 64

// toolNames is the request-local tool namespace. original maps a fitted name
// back to the client's spelling; sent lists every name the model may call.
type toolNames struct {
	original map[string]string
	sent     []string
}

func (names toolNames) restore(name string) string {
	if original, exists := names.original[name]; exists {
		return original
	}
	return name
}

// canExtend reports whether appending fragment to current still names or
// prefixes a declared tool, so a repeated complete name is not doubled when a
// longer sibling only makes its prefix ambiguous.
func (names toolNames) canExtend(current, fragment string) bool {
	if len(names.sent) == 0 {
		return true
	}
	combined := current + fragment
	for _, sent := range names.sent {
		if sent == combined || strings.HasPrefix(sent, combined) {
			return true
		}
	}
	return false
}

// complete reports whether a possibly fragmented name can be published: it
// names a tool, and no longer tool name starts with it.
func (names toolNames) complete(name string) bool {
	known := false
	for _, sent := range names.sent {
		if sent == name {
			known = true
		} else if strings.HasPrefix(sent, name) {
			return false
		}
	}
	return known
}

// fitToolNames assigns each distinct client name an upstream name. Valid names
// reserve their spelling before other names are assigned, independently of
// order. A limit of zero means unlimited.
func fitToolNames(names []string, limit int) (map[string]string, toolNames, bool) {
	forward := make(map[string]string, len(names))
	fitted := toolNames{original: make(map[string]string)}
	taken := make(map[string]bool)
	var unsafe []string
	for _, name := range names {
		if _, exists := forward[name]; exists || name == "" {
			return nil, toolNames{}, false
		}
		forward[name] = name
		if safeChatToolName(name) && (limit == 0 || len(name) <= limit) {
			taken[name] = true
		} else {
			unsafe = append(unsafe, name)
		}
	}
	sort.Strings(unsafe)
	for _, name := range unsafe {
		base := strings.Map(func(r rune) rune {
			if safeChatToolRune(r) {
				return r
			}
			return '_'
		}, name)
		numbered := func(suffix string) string {
			if limit > 0 && len(base)+len(suffix) > limit {
				return base[:limit-len(suffix)] + suffix
			}
			return base + suffix
		}
		candidate := numbered("")
		for n := 2; taken[candidate]; n++ {
			candidate = numbered("_" + strconv.Itoa(n))
		}
		taken[candidate] = true
		forward[name], fitted.original[candidate] = candidate, name
	}
	for _, name := range names {
		fitted.sent = append(fitted.sent, forward[name])
	}
	return forward, fitted, true
}

// fitChatTools keeps a request-local reversible namespace.
func fitChatTools(body map[string]json.RawMessage, messages []chatMessage) (toolNames, error) {
	invalid := func() error { return failure("invalid_request", "invalid Chat function tools or tool selection", 400) }
	var selection string
	functionChoice := false
	if raw, exists := body["tool_choice"]; exists && bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		delete(body, "tool_choice")
	}
	if raw, exists := body["tool_choice"]; exists {
		if json.Unmarshal(raw, &selection) != nil || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			var choice struct {
				Type     string `json:"type"`
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			}
			if json.Unmarshal(raw, &choice) != nil {
				return toolNames{}, invalid()
			}
			switch strings.ToLower(strings.TrimSpace(choice.Type)) {
			case "none", "auto", "required":
				selection = strings.ToLower(strings.TrimSpace(choice.Type))
			case "function":
				functionChoice = true
				selection = strings.TrimSpace(choice.Function.Name)
				if selection == "" {
					return toolNames{}, invalid()
				}
			default:
				return toolNames{}, invalid()
			}
		}
	}
	if functionChoice && (strings.EqualFold(selection, "none") || selection == "auto" || selection == "required") {
		return toolNames{}, failure("invalid_request", "the selected function name conflicts with a WorkBuddy tool selection keyword", 400)
	}
	if legacy := body["function_call"]; nonemptyChatValue(legacy) {
		var value string
		if json.Unmarshal(legacy, &value) != nil || !strings.EqualFold(strings.TrimSpace(value), "none") {
			return toolNames{}, failure("unsupported_feature", "legacy function calls are not supported", 400)
		}
		selection = "none"
	}
	if strings.EqualFold(strings.TrimSpace(selection), "none") {
		for _, key := range []string{"tools", "functions", "tool_choice", "function_call", "parallel_tool_calls"} {
			delete(body, key)
		}
		return toolNames{}, nil
	}
	if nonemptyChatValue(body["functions"]) {
		return toolNames{}, failure("unsupported_feature", "legacy function definitions are not supported", 400)
	}
	var tools []map[string]json.RawMessage
	if raw, exists := body["tools"]; exists && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		if json.Unmarshal(raw, &tools) != nil {
			return toolNames{}, invalid()
		}
	}
	if len(tools) == 0 {
		if _, exists := body["tool_choice"]; exists {
			if selection != "auto" && selection != "required" {
				return toolNames{}, invalid()
			}
			body["tool_choice"] = json.RawMessage(`"` + selection + `"`)
		}
		return toolNames{}, nil
	}
	functions := make([]map[string]json.RawMessage, len(tools))
	originals := make([]string, len(tools))
	changed := false
	for i, tool := range tools {
		var kind, name string
		var function map[string]json.RawMessage
		if raw, exists := tool["type"]; exists {
			if json.Unmarshal(raw, &kind) != nil || kind != "function" {
				return toolNames{}, invalid()
			}
		} else if tool != nil {
			tool["type"] = json.RawMessage(`"function"`)
			changed = true
		}
		if json.Unmarshal(tool["function"], &function) != nil || function == nil || json.Unmarshal(function["name"], &name) != nil || name == "" {
			return toolNames{}, invalid()
		}
		functions[i], originals[i] = function, name
	}
	forward, names, ok := fitToolNames(originals, 0)
	if !ok {
		return toolNames{}, invalid()
	}
	for i, function := range functions {
		functionChanged := false
		if safe := forward[originals[i]]; safe != originals[i] {
			encoded, err := json.Marshal(safe)
			if err != nil {
				return toolNames{}, invalid()
			}
			function["name"] = encoded
			functionChanged = true
		}
		raw := function["parameters"]
		fitted, err := normalizeToolSchema(raw)
		if err != nil {
			return toolNames{}, err
		}
		if !bytes.Equal(fitted, raw) {
			function["parameters"] = fitted
			functionChanged = true
		}
		if functionChanged {
			encoded, err := json.Marshal(function)
			if err != nil {
				return toolNames{}, invalid()
			}
			tools[i]["function"] = encoded
			changed = true
		}
	}
	if changed {
		encoded, err := json.Marshal(tools)
		if err != nil {
			return toolNames{}, invalid()
		}
		body["tools"] = encoded
	}
	if _, exists := body["tool_choice"]; exists {
		if selection != "auto" && selection != "required" {
			safe, exists := forward[selection]
			if !exists {
				return toolNames{}, invalid()
			}
			selection = safe
		}
		encoded, err := json.Marshal(selection)
		if err != nil {
			return toolNames{}, invalid()
		}
		body["tool_choice"] = encoded
	}
	if len(names.original) == 0 {
		return names, nil
	}
	for _, message := range messages {
		if raw := message.fields["tool_calls"]; nonemptyChatValue(raw) {
			var calls []map[string]json.RawMessage
			if json.Unmarshal(raw, &calls) != nil {
				return toolNames{}, invalid()
			}
			changedCalls := false
			for _, call := range calls {
				var function map[string]json.RawMessage
				var name string
				if json.Unmarshal(call["function"], &function) != nil || function == nil || json.Unmarshal(function["name"], &name) != nil {
					return toolNames{}, invalid()
				}
				if safe, exists := forward[name]; exists && safe != name {
					encoded, err := json.Marshal(safe)
					if err != nil {
						return toolNames{}, invalid()
					}
					function["name"] = encoded
					encoded, err = json.Marshal(function)
					if err != nil {
						return toolNames{}, invalid()
					}
					call["function"] = encoded
					changedCalls = true
				}
			}
			if changedCalls {
				encoded, err := json.Marshal(calls)
				if err != nil {
					return toolNames{}, invalid()
				}
				message.fields["tool_calls"] = encoded
			}
		}
		if message.role == "tool" {
			var name string
			if raw, exists := message.fields["name"]; exists {
				if json.Unmarshal(raw, &name) != nil {
					return toolNames{}, invalid()
				}
				if safe, exists := forward[name]; exists {
					encoded, err := json.Marshal(safe)
					if err != nil {
						return toolNames{}, invalid()
					}
					message.fields["name"] = encoded
				}
			}
		}
	}
	return names, nil
}

func safeChatToolName(name string) bool {
	if name == "" {
		return false
	}
	for _, r := range name {
		if !safeChatToolRune(r) {
			return false
		}
	}
	return true
}

func safeChatToolRune(r rune) bool {
	return r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-'
}
