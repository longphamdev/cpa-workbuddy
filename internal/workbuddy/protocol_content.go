package workbuddy

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// The SDK converters skip content they do not recognize. prepareSourceContent
// runs before them, so everything the client sent is carried or refused.

const attributionHeader = "x-anthropic-billing-header:"

// attributionGuard hides the header at the start of a text block from the SDK,
// which deletes such blocks from conversation messages as well.
var attributionGuard = "wb-guard-" + rand.Text() + ":"

type jsonObject = map[string]json.RawMessage

func contentUnsupported(kind string) error {
	if !upstreamCodeValue(kind) {
		kind = "unknown"
	}
	return failure("unsupported_feature", "the selected WorkBuddy model cannot receive "+kind+" content", 400)
}

func contentInvalid(message string) error {
	return failure("invalid_request", message, 400)
}

// rewriteObjects visits every object of a JSON array and stores its changes.
// A missing or null array has nothing to visit.
func rewriteObjects(parent jsonObject, key string, visit func(jsonObject) error) error {
	raw := parent[key]
	if !chatHasJSONValue(raw) {
		return nil
	}
	var rows []jsonObject
	if json.Unmarshal(raw, &rows) != nil || slices.ContainsFunc(rows, func(row jsonObject) bool { return row == nil }) {
		return contentInvalid(key + " must be an array of objects")
	}
	for _, row := range rows {
		if err := visit(row); err != nil {
			return err
		}
	}
	return compatibilitySet(parent, key, rows)
}

// wrapSingleObject accepts the shorthand of one object in place of a list, which
// Google's own request examples use and the SDK ignores.
func wrapSingleObject(parent jsonObject, key string) {
	if raw := bytes.TrimSpace(parent[key]); len(raw) > 0 && raw[0] == '{' {
		parent[key] = slices.Concat([]byte("["), raw, []byte("]"))
	}
}

func contentIsString(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && raw[0] == '"'
}

// prepareSourceContent returns the tool names to restore in the response.
func prepareSourceContent(source, native string, body jsonObject) (toolNames, error) {
	switch source {
	case "openai":
		return prepareOpenAIContent(body, native)
	case "openai-response":
		return toolNames{}, prepareResponsesContent(body, native)
	case "claude":
		return toolNames{}, prepareClaudeContent(body)
	case "gemini":
		return prepareGeminiContent(body, native)
	}
	return toolNames{}, nil
}

// normalizeOpenAIMessage makes a Chat message explicit for either route:
// refusals become assistant text, untyped text parts get their type, and an
// image detail of null counts as absent.
func normalizeOpenAIMessage(fields jsonObject) error {
	content := bytes.TrimSpace(fields["content"])
	if len(content) > 0 && content[0] == '[' {
		var parts []jsonObject
		if json.Unmarshal(content, &parts) != nil {
			return contentInvalid("chat message content must contain text")
		}
		changed := false
		for _, part := range parts {
			kind := compatibilityString(part["type"])
			switch {
			case kind == "refusal" && contentIsString(part["refusal"]):
				part["type"], part["text"] = json.RawMessage(`"text"`), part["refusal"]
				delete(part, "refusal")
				changed = true
			case part["type"] == nil && contentIsString(part["text"]):
				part["type"] = json.RawMessage(`"text"`)
				changed = true
			case kind == "image_url":
				image := decodeJSONObject(part["image_url"])
				if raw, exists := image["detail"]; exists && !chatHasJSONValue(raw) {
					delete(image, "detail")
					if err := compatibilitySet(part, "image_url", image); err != nil {
						return err
					}
					changed = true
				}
			}
		}
		if changed {
			if err := compatibilitySet(fields, "content", parts); err != nil {
				return err
			}
		}
	}
	refusal := compatibilityString(fields["refusal"])
	if refusal == "" || compatibilityString(fields["role"]) != "assistant" {
		return nil
	}
	content = fields["content"]
	delete(fields, "refusal")
	if !nonemptyChatValue(content) {
		return compatibilitySet(fields, "content", refusal)
	}
	var parts []json.RawMessage
	if contentIsString(content) {
		parts = []json.RawMessage{json.RawMessage(`{"type":"text","text":` + string(content) + `}`)}
	} else if json.Unmarshal(content, &parts) != nil {
		return contentInvalid("chat message content must be a string or content array")
	}
	encoded, err := encodeVerbatim(map[string]string{"type": "text", "text": refusal})
	if err != nil {
		return contentInvalid("cannot encode chat message content")
	}
	return compatibilitySet(fields, "content", append(parts, encoded))
}

func invalidOpenAIChatToolChoice() error {
	return failure("invalid_request", "invalid Chat function tools or tool selection", 400)
}

// normalizeOpenAIChatToolChoice mirrors fitChatTools for requests translated
// away from Chat, preserving documented choices and canonicalizing case
// variants so the SDK converters do not silently drop them.
func normalizeOpenAIChatToolChoice(body jsonObject, forward map[string]string) error {
	raw, exists := body["tool_choice"]
	if !exists {
		return nil
	}
	if !chatHasJSONValue(raw) {
		delete(body, "tool_choice")
		return nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var selection string
		if json.Unmarshal(raw, &selection) != nil {
			return invalidOpenAIChatToolChoice()
		}
		if strings.EqualFold(selection, "none") {
			if selection != "none" {
				return compatibilitySet(body, "tool_choice", "none")
			}
			return nil
		}
		if selection == "auto" || selection == "required" {
			return nil
		}
		safe, ok := forward[selection]
		if !ok {
			return invalidOpenAIChatToolChoice()
		}
		choice := make(jsonObject)
		if err := compatibilitySet(choice, "type", "function"); err != nil {
			return err
		}
		function := make(jsonObject)
		if err := compatibilitySet(function, "name", safe); err != nil {
			return err
		}
		if err := compatibilitySet(choice, "function", function); err != nil {
			return err
		}
		return compatibilitySet(body, "tool_choice", choice)
	}
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return invalidOpenAIChatToolChoice()
	}
	var parsed struct {
		Type     string `json:"type"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if json.Unmarshal(raw, &parsed) != nil {
		return invalidOpenAIChatToolChoice()
	}
	choice := decodeJSONObject(raw)
	if choice == nil {
		return invalidOpenAIChatToolChoice()
	}
	kind := strings.ToLower(strings.TrimSpace(parsed.Type))
	switch kind {
	case "none", "auto", "required":
		return compatibilitySet(body, "tool_choice", kind)
	case "function":
		selection := strings.TrimSpace(parsed.Function.Name)
		if selection == "" {
			return invalidOpenAIChatToolChoice()
		}
		if strings.EqualFold(selection, "none") || selection == "auto" || selection == "required" {
			return failure("invalid_request", "the selected function name conflicts with a WorkBuddy tool selection keyword", 400)
		}
		if _, ok := forward[selection]; !ok {
			return invalidOpenAIChatToolChoice()
		}
		if err := renameToolChoice(choice, forward); err != nil {
			return err
		}
		if err := compatibilitySet(choice, "type", "function"); err != nil {
			return err
		}
		return compatibilitySet(body, "tool_choice", choice)
	case "allowed_tools":
		if err := renameToolChoice(choice, forward); err != nil {
			return err
		}
		return compatibilitySet(body, "tool_choice", choice)
	default:
		return invalidOpenAIChatToolChoice()
	}
}

// preserveChatAllowedToolsForClaude turns an allowed_tools selection that matches
// no declared tool into none before translation. The SDK otherwise drops every
// tool definition when no tool matches.
func preserveChatAllowedToolsForClaude(body jsonObject, names toolNames) error {
	choice := decodeJSONObject(body["tool_choice"])
	if choice == nil || strings.ToLower(strings.TrimSpace(compatibilityString(choice["type"]))) != "allowed_tools" {
		return nil
	}
	_, entries := responsesAllowedToolEntries(choice)
	declared := make(map[string]struct{}, len(names.sent))
	for _, name := range names.sent {
		declared[name] = struct{}{}
	}
	for _, entry := range entries {
		name := strings.TrimSpace(compatibilityString(entry["name"]))
		for _, key := range []string{"function", "custom"} {
			if nested := decodeJSONObject(entry[key]); nested != nil && name == "" {
				name = strings.TrimSpace(compatibilityString(nested["name"]))
			}
		}
		if _, ok := declared[name]; ok {
			return nil
		}
	}
	return compatibilitySet(body, "tool_choice", "none")
}

func prepareOpenAIContent(body jsonObject, native string) (toolNames, error) {
	if nonemptyChatValue(body["functions"]) || nonemptyChatValue(body["function_call"]) && !strings.EqualFold(compatibilityString(body["function_call"]), "none") {
		return toolNames{}, failure("unsupported_feature", "legacy function definitions are not supported", 400)
	}
	var declared []string
	err := rewriteObjects(body, "tools", func(tool jsonObject) error {
		if _, exists := tool["type"]; !exists {
			tool["type"] = json.RawMessage(`"function"`)
		}
		name := compatibilityString(decodeJSONObject(tool["function"])["name"])
		if compatibilityString(tool["type"]) != "function" || name == "" {
			return contentInvalid("invalid Chat function tools or tool selection")
		}
		declared = append(declared, name)
		return nil
	})
	if err != nil {
		return toolNames{}, err
	}
	forward, names, ok := fitToolNames(declared, messagesToolNameLimit)
	if !ok {
		return toolNames{}, contentInvalid("Chat function tools must have distinct names")
	}
	rename := func(owner jsonObject) error {
		function := decodeJSONObject(owner["function"])
		if safe, exists := forward[compatibilityString(function["name"])]; exists {
			if err := compatibilitySet(function, "name", safe); err != nil {
				return err
			}
			return compatibilitySet(owner, "function", function)
		}
		return nil
	}
	if err := rewriteObjects(body, "tools", rename); err != nil {
		return toolNames{}, err
	}
	if err := normalizeOpenAIChatToolChoice(body, forward); err != nil {
		return toolNames{}, err
	}
	if native == "claude" {
		if err := preserveChatAllowedToolsForClaude(body, names); err != nil {
			return toolNames{}, err
		}
	}
	return names, rewriteObjects(body, "messages", func(message jsonObject) error {
		role := compatibilityString(message["role"])
		switch role {
		case "system", "developer", "user", "assistant", "tool":
		default:
			return contentInvalid("unsupported chat message role")
		}
		if nonemptyChatValue(message["function_call"]) || nonemptyChatValue(message["audio"]) {
			return failure("unsupported_feature", "legacy function calls and audio are not supported by text chat execution", 400)
		}
		if err := normalizeOpenAIMessage(message); err != nil {
			return err
		}
		if content := message["content"]; nonemptyChatValue(content) && !contentIsString(content) {
			err := rewriteObjects(message, "content", func(part jsonObject) error {
				kind := compatibilityString(part["type"])
				switch {
				case kind == "text":
					if !contentIsString(part["text"]) {
						return contentInvalid("chat content parts require text strings")
					}
					return nil
				case role == "system" || role == "developer":
				case kind == "image_url":
					if err := validateChatImagePart(part); err != nil {
						return err
					}
					url := compatibilityString(decodeJSONObject(part["image_url"])["url"])
					if !strings.HasPrefix(url, "data:") || strings.Contains(url, ",") {
						return nil
					}
				}
				return contentUnsupported(kind)
			})
			if err != nil {
				return err
			}
		}
		if role != "assistant" {
			return nil
		}
		return rewriteObjects(message, "tool_calls", func(call jsonObject) error {
			if _, exists := call["type"]; !exists {
				call["type"] = json.RawMessage(`"function"`)
			}
			if compatibilityString(call["type"]) != "function" {
				return contentUnsupported(compatibilityString(call["type"]))
			}
			function := decodeJSONObject(call["function"])
			if function == nil {
				return contentInvalid("chat tool calls require a function")
			}
			if err := carryArguments(function); err != nil {
				return err
			}
			if err := compatibilitySet(call, "function", function); err != nil {
				return err
			}
			return rename(call)
		})
	})
}

// carryArguments keeps historical arguments that are not a JSON object, for
// example a call cut off by the token limit. Messages accepts objects only.
func carryArguments(owner jsonObject) error {
	raw := bytes.TrimSpace(owner["arguments"])
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	text := compatibilityString(raw)
	if contentIsString(raw) {
		if strings.TrimSpace(text) == "" || decodeJSONObject(json.RawMessage(text)) != nil {
			return nil
		}
	} else {
		if decodeJSONObject(raw) != nil {
			return nil
		}
		text = string(raw)
	}
	wrapped, err := encodeVerbatim(map[string]string{"invalid_arguments": text})
	if err != nil {
		return contentInvalid("cannot encode tool arguments")
	}
	return compatibilitySet(owner, "arguments", string(wrapped))
}

// renameToolChoice covers a selected function and allowed_tools lists.
func renameToolChoice(choice jsonObject, forward map[string]string) error {
	for key, raw := range choice {
		if key == "name" {
			if safe, exists := forward[strings.TrimSpace(compatibilityString(raw))]; exists {
				if err := compatibilitySet(choice, key, safe); err != nil {
					return err
				}
			}
		} else if child := decodeJSONObject(raw); child != nil {
			if err := renameToolChoice(child, forward); err != nil {
				return err
			}
			if err := compatibilitySet(choice, key, child); err != nil {
				return err
			}
		} else if key == "tools" {
			if err := rewriteObjects(choice, key, func(tool jsonObject) error { return renameToolChoice(tool, forward) }); err != nil {
				return err
			}
		}
	}
	return nil
}

// guardAttributionText hides a leading billing header from the SDK, which
// deletes whole text blocks that begin with it. The header is restored after
// translation so the compatibility pass removes only the header line.
func guardAttributionText(text string) string {
	prefix, rest, found := strings.Cut(text, attributionHeader)
	if found && strings.TrimSpace(prefix) == "" {
		return prefix + attributionGuard + rest
	}
	return text
}

func guardAttributionBlock(block jsonObject) error {
	if kind := compatibilityString(block["type"]); kind != "text" {
		return nil
	}
	text := compatibilityString(block["text"])
	if next := guardAttributionText(text); next != text {
		return compatibilitySet(block, "text", next)
	}
	return nil
}

// stripLeadingAttributionHeader removes only a leading billing header line
// from client-generated system text. The rest of the block is instructions.
func stripLeadingAttributionHeader(text string) string {
	prefix, rest, found := strings.Cut(text, attributionHeader)
	if !found || strings.TrimSpace(prefix) != "" {
		return text
	}
	_, following, _ := strings.Cut(rest, "\n")
	return following
}

func stripAttributionSystemText(raw json.RawMessage) (json.RawMessage, bool, error) {
	if contentIsString(raw) {
		text := compatibilityString(raw)
		next := stripLeadingAttributionHeader(text)
		if next == text {
			return raw, false, nil
		}
		encoded, err := encodeVerbatim(next)
		return encoded, true, err
	}
	var blocks []jsonObject
	if json.Unmarshal(raw, &blocks) != nil || slices.ContainsFunc(blocks, func(block jsonObject) bool { return block == nil }) {
		return raw, false, contentInvalid("system must be an array of text objects")
	}
	changed := false
	for _, block := range blocks {
		if compatibilityString(block["type"]) != "text" {
			continue
		}
		text := compatibilityString(block["text"])
		next := stripLeadingAttributionHeader(text)
		if next == text {
			continue
		}
		if err := compatibilitySet(block, "text", next); err != nil {
			return raw, false, err
		}
		changed = true
	}
	if !changed {
		return raw, false, nil
	}
	encoded, err := encodeVerbatim(blocks)
	return encoded, true, err
}

func prepareClaudeContent(body jsonObject) error {
	err := rewriteObjects(body, "tools", func(tool jsonObject) error {
		kind := compatibilityString(tool["type"])
		if kind != "" && kind != "custom" && !chatHasJSONValue(tool["input_schema"]) {
			return failure("unsupported_feature", "the selected WorkBuddy model does not support Anthropic built-in tools such as web search", 400)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if system := body["system"]; nonemptyChatValue(system) {
		if !contentIsString(system) {
			err := rewriteObjects(body, "system", func(block jsonObject) error {
				if kind := compatibilityString(block["type"]); kind != "text" {
					return contentUnsupported(kind)
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
		next, changed, err := stripAttributionSystemText(body["system"])
		if err != nil {
			return err
		}
		if changed {
			body["system"] = next
		}
	}
	return rewriteObjects(body, "messages", func(message jsonObject) error {
		role := compatibilityString(message["role"])
		if role != "user" && role != "assistant" && role != "system" {
			return contentInvalid("invalid Messages history role")
		}
		if contentIsString(message["content"]) {
			if role == "system" {
				text := compatibilityString(message["content"])
				if next := stripLeadingAttributionHeader(text); next != text {
					return compatibilitySet(message, "content", next)
				}
			}
			return nil
		}
		return rewriteObjects(message, "content", func(block jsonObject) error {
			kind := compatibilityString(block["type"])
			switch {
			case kind == "text":
				if role == "system" {
					text := compatibilityString(block["text"])
					if next := stripLeadingAttributionHeader(text); next != text {
						return compatibilitySet(block, "text", next)
					}
					return nil
				}
				return guardAttributionBlock(block)
			case kind == "image" && role != "system":
				return validateMessagesImage(block["source"])
			case kind == "document" && role == "user" && compatibilityString(decodeJSONObject(block["source"])["type"]) == "base64":
				return nil // The Chat reader refuses the resulting file part.
			case kind == "tool_use" && role == "assistant", kind == "tool_result" && role != "system",
				kind == "thinking", kind == "redacted_thinking",
				role == "system" && (kind == "tool_addition" || kind == "tool_removal"):
				return nil
			}
			return contentUnsupported(kind)
		})
	})
}

type omittedBuiltinTools struct {
	aliases map[string]string
	order   []string
}

func normalizeBuiltinName(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	name = strings.ReplaceAll(name, "_", "")
	return strings.ReplaceAll(name, "-", "")
}

func (o *omittedBuiltinTools) add(alias, display string) {
	if o.aliases == nil {
		o.aliases = make(map[string]string)
	}
	key := normalizeBuiltinName(alias)
	if key == "" {
		return
	}
	if _, exists := o.aliases[key]; exists {
		return
	}
	o.aliases[key] = display
	o.order = append(o.order, display)
}

func (o *omittedBuiltinTools) match(name string) (string, bool) {
	if o == nil {
		return "", false
	}
	display, ok := o.aliases[normalizeBuiltinName(name)]
	return display, ok
}

func (o *omittedBuiltinTools) first() string {
	if o == nil || len(o.order) == 0 {
		return "built-in tool"
	}
	return o.order[0]
}

func forcedBuiltinError(name string) error {
	return failure("unsupported_feature", "the selected WorkBuddy model does not support forcing built-in tool "+name, 400)
}

func camelToSnakeName(name string) string {
	var out strings.Builder
	for i, r := range name {
		if r >= 'A' && r <= 'Z' {
			if i > 0 {
				out.WriteByte('_')
			}
			out.WriteRune(r + ('a' - 'A'))
		} else {
			out.WriteRune(r)
		}
	}
	return out.String()
}

func geminiBuiltinDisplay(key string) string {
	key = strings.TrimSpace(key)
	snake := camelToSnakeName(key)
	if snake == key || snake == "" {
		return key
	}
	return key + " (" + snake + ")"
}

func responsesWebSearchEnabled(tool jsonObject) bool {
	raw := tool["external_web_access"]
	if !chatHasJSONValue(raw) {
		return true
	}
	var enabled bool
	return json.Unmarshal(raw, &enabled) != nil || enabled
}

func sanitizeResponsesTool(tool jsonObject, native string, omitted *omittedBuiltinTools, nested bool) (bool, error) {
	toolType := strings.ToLower(strings.TrimSpace(compatibilityString(tool["type"])))
	if toolType == "" || toolType == "function" || toolType == "custom" {
		return true, nil
	}
	if !nested {
		switch toolType {
		case "namespace":
			raw := tool["tools"]
			if !chatHasJSONValue(raw) {
				return false, nil
			}
			var rows []jsonObject
			if json.Unmarshal(raw, &rows) != nil {
				return false, contentInvalid("tools must be an array of objects")
			}
			hadChildren := len(rows) > 0
			if err := sanitizeResponsesTools(tool, "tools", native, omitted, true); err != nil {
				return false, err
			}
			if hadChildren && !chatHasJSONValue(tool["tools"]) {
				return false, nil
			}
			if raw := tool["tools"]; chatHasJSONValue(raw) {
				var kept []json.RawMessage
				if json.Unmarshal(raw, &kept) == nil && len(kept) == 0 {
					return false, nil
				}
			}
			return true, nil
		case "shell":
			environment := decodeJSONObject(tool["environment"])
			if native == "openai" && strings.EqualFold(strings.TrimSpace(compatibilityString(environment["type"])), "local") {
				return true, nil
			}
		case "tool_search":
			if native == "openai" && strings.EqualFold(strings.TrimSpace(compatibilityString(tool["execution"])), "client") {
				return true, nil
			}
		case "web_search":
			if native == "claude" && responsesWebSearchEnabled(tool) {
				return true, nil
			}
		}
	}
	name := compatibilityString(tool["name"])
	if name == "" {
		name = compatibilityString(tool["type"])
	}
	if name == "" {
		name = "built-in"
	}
	omitted.add(name, name)
	if toolType != "" {
		omitted.add(toolType, compatibilityString(tool["type"]))
	}
	return false, nil
}

func sanitizeResponsesTools(parent jsonObject, key, native string, omitted *omittedBuiltinTools, nested bool) error {
	raw := parent[key]
	if !chatHasJSONValue(raw) {
		return nil
	}
	var rows []jsonObject
	if json.Unmarshal(raw, &rows) != nil || slices.ContainsFunc(rows, func(row jsonObject) bool { return row == nil }) {
		return contentInvalid(key + " must be an array of objects")
	}
	kept := make([]jsonObject, 0, len(rows))
	changed := false
	for _, row := range rows {
		keep, err := sanitizeResponsesTool(row, native, omitted, nested)
		if err != nil {
			return err
		}
		if keep {
			kept = append(kept, row)
		} else {
			changed = true
		}
	}
	if !changed {
		return nil
	}
	if len(kept) == 0 {
		delete(parent, key)
		return nil
	}
	return compatibilitySet(parent, key, kept)
}

func responsesBuiltinSupportedOnRoute(toolType, native string) bool {
	switch toolType {
	case "web_search":
		return native == "claude"
	case "shell", "tool_search":
		return native == "openai"
	default:
		return false
	}
}

func responsesWebSearchNames(body jsonObject) []string {
	var names []string
	collect := func(raw json.RawMessage) {
		var tools []jsonObject
		if json.Unmarshal(raw, &tools) != nil {
			return
		}
		for _, tool := range tools {
			if strings.ToLower(strings.TrimSpace(compatibilityString(tool["type"]))) != "web_search" || !responsesWebSearchEnabled(tool) {
				continue
			}
			name := strings.TrimSpace(compatibilityString(tool["name"]))
			if name == "" {
				name = "web_search"
			}
			names = append(names, name)
		}
	}
	collect(body["tools"])
	if raw := body["input"]; chatHasJSONValue(raw) {
		var items []jsonObject
		if json.Unmarshal(raw, &items) == nil {
			for _, item := range items {
				if compatibilityString(item["type"]) == "additional_tools" {
					collect(item["tools"])
				}
			}
		}
	}
	return names
}

func forceResponsesWebSearchChoice(body jsonObject, choice jsonObject) error {
	choiceName := strings.TrimSpace(compatibilityString(choice["name"]))
	declared := responsesWebSearchNames(body)
	name := ""
	if choiceName != "" {
		for _, candidate := range declared {
			if candidate == choiceName {
				name = candidate
				break
			}
		}
	} else if len(declared) > 0 {
		name = declared[0]
		for _, candidate := range declared {
			if candidate == "web_search" {
				name = candidate
				break
			}
		}
	}
	if name == "" {
		if choiceName == "" {
			choiceName = "web_search"
		}
		return forcedBuiltinError(choiceName)
	}
	rewritten := map[string]json.RawMessage{}
	if err := compatibilitySet(rewritten, "type", "function"); err != nil {
		return err
	}
	if err := compatibilitySet(rewritten, "name", name); err != nil {
		return err
	}
	return compatibilitySet(body, "tool_choice", rewritten)
}

func responsesForcedBuiltin(choice jsonObject, native string, omitted *omittedBuiltinTools) (string, bool) {
	if choice == nil {
		return "", false
	}
	choiceType := strings.ToLower(strings.TrimSpace(compatibilityString(choice["type"])))
	name := strings.TrimSpace(compatibilityString(choice["name"]))
	if name == "" {
		name = strings.TrimSpace(compatibilityString(choice["type"]))
	}
	switch choiceType {
	case "", "function", "custom", "auto", "none", "required":
		return "", false
	case "allowed_tools":
		if raw := choice["tools"]; chatHasJSONValue(raw) {
			var rows []jsonObject
			if json.Unmarshal(raw, &rows) == nil {
				for _, row := range rows {
					if badName, bad := responsesForcedBuiltin(row, native, omitted); bad {
						return badName, true
					}
				}
			}
		}
		return "", false
	}
	if display, ok := omitted.match(choiceType); ok {
		return display, true
	}
	if display, ok := omitted.match(name); ok {
		return display, true
	}
	if !responsesBuiltinSupportedOnRoute(choiceType, native) {
		if name == "" {
			name = choiceType
		}
		return name, true
	}
	return "", false
}

func responsesHasToolDeclarations(body jsonObject) bool {
	hasRows := func(raw json.RawMessage) bool {
		var rows []json.RawMessage
		return chatHasJSONValue(raw) && json.Unmarshal(raw, &rows) == nil && len(rows) > 0
	}
	if hasRows(body["tools"]) {
		return true
	}
	if raw := body["input"]; chatHasJSONValue(raw) {
		var items []jsonObject
		if json.Unmarshal(raw, &items) == nil {
			for _, item := range items {
				switch compatibilityString(item["type"]) {
				case "additional_tools", "tool_search_output":
					if hasRows(item["tools"]) {
						return true
					}
				}
			}
		}
	}
	return false
}

func responsesQualifiedToolName(namespaceName, childName string) string {
	namespaceName = strings.TrimSpace(namespaceName)
	childName = strings.TrimSpace(childName)
	if childName == "" || namespaceName == "" || strings.HasPrefix(childName, "mcp__") {
		return childName
	}
	if childName == namespaceName || strings.HasPrefix(childName, namespaceName+"__") {
		return childName
	}
	if strings.HasSuffix(namespaceName, "__") {
		return namespaceName + childName
	}
	return namespaceName + "__" + childName
}

func responsesDeclaredToolNames(body jsonObject) map[string]struct{} {
	names := make(map[string]struct{})
	var addTool func(tool jsonObject, namespaceName string)
	addTool = func(tool jsonObject, namespaceName string) {
		if tool == nil {
			return
		}
		kind := strings.ToLower(strings.TrimSpace(compatibilityString(tool["type"])))
		switch kind {
		case "", "function", "custom":
			name := strings.TrimSpace(compatibilityString(tool["name"]))
			if name == "" {
				return
			}
			names[name] = struct{}{}
			if qualified := responsesQualifiedToolName(namespaceName, name); qualified != "" {
				names[qualified] = struct{}{}
			}
		case "namespace":
			namespace := strings.TrimSpace(compatibilityString(tool["name"]))
			if namespaceName != "" {
				namespace = responsesQualifiedToolName(namespaceName, namespace)
			}
			var children []jsonObject
			if json.Unmarshal(tool["tools"], &children) == nil {
				for _, child := range children {
					addTool(child, namespace)
				}
			}
		case "web_search":
			if !responsesWebSearchEnabled(tool) {
				return
			}
			name := strings.TrimSpace(compatibilityString(tool["name"]))
			if name == "" {
				name = "web_search"
			}
			names[name] = struct{}{}
		}
	}
	addList := func(raw json.RawMessage) {
		var tools []jsonObject
		if json.Unmarshal(raw, &tools) != nil {
			return
		}
		for _, tool := range tools {
			addTool(tool, "")
		}
	}
	addList(body["tools"])
	if raw := body["input"]; chatHasJSONValue(raw) {
		var items []jsonObject
		if json.Unmarshal(raw, &items) == nil {
			for _, item := range items {
				switch compatibilityString(item["type"]) {
				case "additional_tools", "tool_search_output":
					addList(item["tools"])
				}
			}
		}
	}
	return names
}

// normalizeResponsesToolChoice applies the same Chat selection rules to
// Responses requests on either upstream protocol.
func normalizeResponsesToolChoice(body jsonObject) error {
	raw, exists := body["tool_choice"]
	if !exists || !chatHasJSONValue(raw) {
		return nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var selection string
		if json.Unmarshal(raw, &selection) != nil {
			return invalidOpenAIChatToolChoice()
		}
		if selection == "auto" || selection == "required" || selection == "none" {
			return nil
		}
		if strings.EqualFold(selection, "none") {
			return compatibilitySet(body, "tool_choice", "none")
		}
		if _, ok := responsesDeclaredToolNames(body)[selection]; !ok {
			return invalidOpenAIChatToolChoice()
		}
		choice := make(jsonObject)
		if err := compatibilitySet(choice, "type", "function"); err != nil {
			return err
		}
		if err := compatibilitySet(choice, "name", selection); err != nil {
			return err
		}
		return compatibilitySet(body, "tool_choice", choice)
	}
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return invalidOpenAIChatToolChoice()
	}
	choice := decodeJSONObject(raw)
	if choice == nil {
		return invalidOpenAIChatToolChoice()
	}
	kind := ""
	if rawKind, exists := choice["type"]; exists && chatHasJSONValue(rawKind) {
		if json.Unmarshal(rawKind, &kind) != nil {
			return invalidOpenAIChatToolChoice()
		}
	}
	kind = strings.TrimSpace(kind)
	lower := strings.ToLower(kind)
	switch lower {
	case "function", "custom":
		if kind != lower {
			if err := compatibilitySet(choice, "type", lower); err != nil {
				return err
			}
		}
		name := strings.TrimSpace(compatibilityString(choice["name"]))
		namespace := strings.TrimSpace(compatibilityString(choice["namespace"]))
		for _, key := range []string{"function", "custom"} {
			nested := decodeJSONObject(choice[key])
			if nested == nil {
				continue
			}
			if name == "" {
				name = strings.TrimSpace(compatibilityString(nested["name"]))
			}
			if namespace == "" {
				namespace = strings.TrimSpace(compatibilityString(nested["namespace"]))
			}
		}
		if name == "" {
			return invalidOpenAIChatToolChoice()
		}
		target := name
		if namespace != "" {
			target = responsesQualifiedToolName(namespace, name)
		}
		if _, ok := responsesDeclaredToolNames(body)[target]; !ok {
			return invalidOpenAIChatToolChoice()
		}
		if kind != lower {
			return compatibilitySet(body, "tool_choice", choice)
		}
		return nil
	case "none", "auto", "required":
		return compatibilitySet(body, "tool_choice", lower)
	case "":
		return invalidOpenAIChatToolChoice()
	default:
		return nil
	}
}

func prepareResponsesContent(body jsonObject, native string) error {
	for _, field := range []string{"previous_response_id", "conversation", "prompt"} {
		if nonemptyChatValue(body[field]) {
			return failure("unsupported_feature", field+" is not supported because WorkBuddy stores no responses; send the full input instead", 400)
		}
	}
	var omitted omittedBuiltinTools
	if err := sanitizeResponsesTools(body, "tools", native, &omitted, false); err != nil {
		return err
	}
	if !contentIsString(body["input"]) {
		err := rewriteObjects(body, "input", func(item jsonObject) error {
			kind := compatibilityString(item["type"])
			role := compatibilityString(item["role"])
			switch kind {
			case "", "message":
				switch role {
				case "user", "assistant", "system", "developer":
				default:
					return contentInvalid("unsupported Responses message role")
				}
				if contentIsString(item["content"]) {
					return nil
				}
				return rewriteObjects(item, "content", func(part jsonObject) error {
					return prepareResponsesPart(part, role, native, false)
				})
			case "function_call", "custom_tool_call":
				if native == "claude" && kind == "function_call" {
					return carryArguments(item)
				}
				return nil
			case "function_call_output", "custom_tool_call_output":
				// The Chat converter carries every part of a tool result by itself.
				if output := bytes.TrimSpace(item["output"]); native == "openai" || len(output) == 0 || output[0] != '[' {
					return nil
				}
				return rewriteObjects(item, "output", func(part jsonObject) error {
					return prepareResponsesPart(part, "user", native, true)
				})
			case "reasoning", "web_search_call":
				// A search record holds no answer text; the reply that used it follows.
				return nil
			case "additional_tools":
				return sanitizeResponsesTools(item, "tools", native, &omitted, false)
			case "agent_message":
				if native == "claude" {
					return nil
				}
			case "tool_search_output":
				if native == "openai" {
					return sanitizeResponsesTools(item, "tools", native, &omitted, false)
				}
			case "shell_call", "shell_call_output", "tool_search_call":
				if native == "openai" {
					return nil
				}
			}
			return contentUnsupported(kind)
		})
		if err != nil {
			return err
		}
	}
	if choice := decodeJSONObject(body["tool_choice"]); choice != nil {
		if name, bad := responsesForcedBuiltin(choice, native, &omitted); bad {
			return forcedBuiltinError(name)
		}
		if native == "claude" && strings.EqualFold(strings.TrimSpace(compatibilityString(choice["type"])), "web_search") {
			if err := forceResponsesWebSearchChoice(body, choice); err != nil {
				return err
			}
		}
	} else if strings.EqualFold(strings.TrimSpace(compatibilityString(body["tool_choice"])), "required") {
		if len(omitted.order) > 0 && !responsesHasToolDeclarations(body) {
			return forcedBuiltinError(omitted.first())
		}
	}
	return normalizeResponsesToolChoice(body)
}

func responsesAllowedToolEntries(choice jsonObject) (mode string, entries []jsonObject) {
	container := decodeJSONObject(choice["allowed_tools"])
	if container == nil {
		container = choice
	}
	mode = strings.ToLower(strings.TrimSpace(compatibilityString(container["mode"])))
	if mode == "" {
		mode = strings.ToLower(strings.TrimSpace(compatibilityString(choice["mode"])))
	}
	raw := container["tools"]
	if !chatHasJSONValue(raw) {
		raw = choice["tools"]
	}
	_ = json.Unmarshal(raw, &entries)
	return mode, entries
}

func claudeSanitizedToolName(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	s := b.String()
	if len(s) > 64 {
		s = s[:64]
	}
	if s == "" {
		s = "_"
	}
	return s
}

type claudeResponsesTool struct {
	identity  string
	childName string
	kind      string
	direct    bool
	priority  int
	order     int
}

func claudeToolNameValid(name string) bool {
	if len(name) == 0 || len(name) > 64 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

func claudeResponsesToolDescriptors(body jsonObject) []claudeResponsesTool {
	var descriptors []claudeResponsesTool
	appendTools := func(raw json.RawMessage, priority int) {
		var tools []jsonObject
		if json.Unmarshal(raw, &tools) != nil {
			return
		}
		for _, tool := range tools {
			kind := strings.ToLower(strings.TrimSpace(compatibilityString(tool["type"])))
			switch kind {
			case "", "function", "custom":
				if kind == "" {
					kind = "function"
				}
				name := strings.TrimSpace(compatibilityString(tool["name"]))
				if name == "" {
					name = strings.TrimSpace(compatibilityString(decodeJSONObject(tool["function"])["name"]))
				}
				if name != "" {
					descriptors = append(descriptors, claudeResponsesTool{identity: name, kind: kind, direct: true, priority: priority, order: len(descriptors)})
				}
			case "namespace":
				namespace := strings.TrimSpace(compatibilityString(tool["name"]))
				var children []jsonObject
				if json.Unmarshal(tool["tools"], &children) != nil {
					continue
				}
				for _, child := range children {
					childKind := strings.ToLower(strings.TrimSpace(compatibilityString(child["type"])))
					if childKind != "" && childKind != "function" && childKind != "custom" {
						continue
					}
					if childKind == "" {
						childKind = "function"
					}
					childName := strings.TrimSpace(compatibilityString(child["name"]))
					if childName == "" {
						childName = strings.TrimSpace(compatibilityString(decodeJSONObject(child["function"])["name"]))
					}
					if childName == "" {
						continue
					}
					qualified := responsesQualifiedToolName(namespace, childName)
					descriptors = append(descriptors, claudeResponsesTool{identity: qualified, childName: childName, kind: childKind, priority: priority, order: len(descriptors)})
				}
			case "web_search":
				if !responsesWebSearchEnabled(tool) {
					continue
				}
				name := strings.TrimSpace(compatibilityString(tool["name"]))
				if name == "" {
					name = "web_search"
				}
				descriptors = append(descriptors, claudeResponsesTool{identity: name, kind: "web_search", direct: true, priority: priority, order: len(descriptors)})
			}
		}
	}
	appendTools(body["tools"], 0)
	if raw := body["input"]; chatHasJSONValue(raw) {
		var items []jsonObject
		if json.Unmarshal(raw, &items) == nil {
			for _, item := range items {
				switch compatibilityString(item["type"]) {
				case "additional_tools":
					appendTools(item["tools"], 1)
				case "tool_search_output":
					appendTools(item["tools"], 2)
				}
			}
		}
	}
	return descriptors
}

// responsesClaudeToolAliases maps Responses tool names to the Claude names the
// converter actually emits, including its hash suffix for colliding or
// shortened names.
func responsesClaudeToolAliases(body jsonObject) map[string]string {
	descriptors := claudeResponsesToolDescriptors(body)
	winners := make(map[string]claudeResponsesTool)
	for _, descriptor := range descriptors {
		current, exists := winners[descriptor.identity]
		precedes := !exists || descriptor.priority < current.priority ||
			descriptor.priority == current.priority && descriptor.direct && !current.direct ||
			descriptor.priority == current.priority && descriptor.direct == current.direct && descriptor.order < current.order
		if precedes {
			winners[descriptor.identity] = descriptor
		}
	}
	ordered := make([]claudeResponsesTool, 0, len(winners))
	for _, descriptor := range winners {
		ordered = append(ordered, descriptor)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].order < ordered[j].order })
	taken := make(map[string]bool)
	assigned := make(map[string]string)
	assign := func(identity, name string) {
		assigned[identity] = name
		taken[name] = true
	}
	for _, descriptor := range ordered {
		if descriptor.kind != "function" && descriptor.kind != "custom" {
			assign(descriptor.identity, descriptor.identity)
		}
	}
	var changed []string
	for _, descriptor := range ordered {
		if descriptor.kind != "function" && descriptor.kind != "custom" {
			continue
		}
		if claudeToolNameValid(descriptor.identity) && !taken[descriptor.identity] {
			assign(descriptor.identity, descriptor.identity)
			continue
		}
		changed = append(changed, descriptor.identity)
	}
	count := make(map[string]int)
	for _, identity := range changed {
		count[claudeSanitizedToolName(identity)]++
	}
	var hashed []string
	for _, identity := range changed {
		base := claudeSanitizedToolName(identity)
		if count[base] == 1 && !taken[base] {
			assign(identity, base)
		} else {
			hashed = append(hashed, identity)
		}
	}
	sort.Strings(hashed)
	for _, identity := range hashed {
		base := claudeSanitizedToolName(identity)
		if len(base) > 53 {
			base = base[:53]
		}
		for n := 0; ; n++ {
			seed := identity
			if n > 0 {
				seed += "\x00" + strconv.Itoa(n)
			}
			sum := sha256.Sum256([]byte(seed))
			if name := base + "_" + hex.EncodeToString(sum[:])[:10]; !taken[name] {
				assign(identity, name)
				break
			}
		}
	}
	aliases := make(map[string]string, len(assigned)*2)
	for _, descriptor := range ordered {
		name, ok := assigned[descriptor.identity]
		if !ok {
			continue
		}
		aliases[descriptor.identity] = name
		if descriptor.childName != "" {
			if _, exists := aliases[descriptor.childName]; !exists {
				aliases[descriptor.childName] = name
			}
		}
	}
	return aliases
}

func responsesAllowedClaudeNames(body jsonObject, entries []jsonObject) (map[string]struct{}, int) {
	aliases := responsesClaudeToolAliases(body)
	allowed := make(map[string]struct{})
	matched := 0
	for _, entry := range entries {
		kind := strings.ToLower(strings.TrimSpace(compatibilityString(entry["type"])))
		name := strings.TrimSpace(compatibilityString(entry["name"]))
		namespace := strings.TrimSpace(compatibilityString(entry["namespace"]))
		for _, key := range []string{"function", "custom"} {
			nested := decodeJSONObject(entry[key])
			if nested == nil {
				continue
			}
			if name == "" {
				name = strings.TrimSpace(compatibilityString(nested["name"]))
			}
			if namespace == "" {
				namespace = strings.TrimSpace(compatibilityString(nested["namespace"]))
			}
		}
		if name == "" && kind == "web_search" {
			name = "web_search"
		}
		if name == "" {
			continue
		}
		qualified := responsesQualifiedToolName(namespace, name)
		identity, found := aliases[qualified]
		if !found {
			identity, found = aliases[name]
		}
		if found {
			allowed[identity] = struct{}{}
			matched++
			continue
		}
		entryFound := false
		for alias, claudeName := range aliases {
			if claudeSanitizedToolName(alias) == claudeSanitizedToolName(qualified) || claudeSanitizedToolName(alias) == claudeSanitizedToolName(name) {
				allowed[claudeName] = struct{}{}
				entryFound = true
			}
		}
		if entryFound {
			matched++
		}
	}
	return allowed, matched
}

func finishClaudeResponsesControls(body, request jsonObject) error {
	raw, exists := body["tool_choice"]
	if !exists || !chatHasJSONValue(raw) {
		return nil
	}
	if contentIsString(raw) {
		var selection string
		if json.Unmarshal(raw, &selection) == nil && strings.EqualFold(strings.TrimSpace(selection), "none") {
			return compatibilitySet(request, "tool_choice", decodeJSONObject(json.RawMessage(`{"type":"none"}`)))
		}
		return nil
	}
	choice := decodeJSONObject(raw)
	if choice == nil {
		return nil
	}
	kind := strings.ToLower(strings.TrimSpace(compatibilityString(choice["type"])))
	if kind == "none" {
		return compatibilitySet(request, "tool_choice", decodeJSONObject(json.RawMessage(`{"type":"none"}`)))
	}
	if kind != "allowed_tools" {
		return nil
	}
	mode, entries := responsesAllowedToolEntries(choice)
	allowed, matched := responsesAllowedClaudeNames(body, entries)
	var translated []jsonObject
	_ = json.Unmarshal(request["tools"], &translated)
	kept := make([]jsonObject, 0, len(translated))
	for _, tool := range translated {
		if _, ok := allowed[strings.TrimSpace(compatibilityString(tool["name"]))]; ok {
			kept = append(kept, tool)
		}
	}
	if matched == 0 || len(kept) == 0 {
		return compatibilitySet(request, "tool_choice", decodeJSONObject(json.RawMessage(`{"type":"none"}`)))
	}
	if err := compatibilitySet(request, "tools", kept); err != nil {
		return err
	}
	var toolChoice jsonObject
	if mode == "required" {
		toolChoice = decodeJSONObject(json.RawMessage(`{"type":"any"}`))
	} else {
		toolChoice = decodeJSONObject(json.RawMessage(`{"type":"auto"}`))
	}
	return compatibilitySet(request, "tool_choice", toolChoice)
}

func ensureClaudeToolChoiceHasTools(request jsonObject) {
	raw, exists := request["tools"]
	if !exists {
		delete(request, "tool_choice")
		return
	}
	var tools []jsonObject
	if json.Unmarshal(raw, &tools) != nil || len(tools) == 0 {
		delete(request, "tool_choice")
	}
}

func prepareResponsesPart(part jsonObject, role, native string, toolOutput bool) error {
	kind := compatibilityString(part["type"])
	switch kind {
	case "refusal":
		part["text"] = part["refusal"]
		delete(part, "refusal")
		fallthrough
	case "", "text", "input_text", "output_text":
		if !contentIsString(part["text"]) {
			return contentInvalid("Responses text parts require text strings")
		}
		part["type"] = json.RawMessage(`"input_text"`)
		if role == "assistant" {
			part["type"] = json.RawMessage(`"output_text"`)
		}
		return nil
	case "input_image":
		if raw, exists := part["detail"]; exists && !chatHasJSONValue(raw) {
			delete(part, "detail")
		}
		url := compatibilityString(part["image_url"])
		if url != "" && (!strings.HasPrefix(url, "data:") || strings.Contains(url, ";base64,")) {
			return nil
		}
	case "input_file":
		if native == "claude" && compatibilityString(part["file_data"]) != "" {
			return nil
		}
	case "input_audio":
	default:
		if toolOutput {
			raw, err := encodeVerbatim(part)
			if err != nil {
				return contentInvalid("cannot encode tool output")
			}
			clear(part)
			part["type"] = json.RawMessage(`"input_text"`)
			return compatibilitySet(part, "text", string(raw))
		}
	}
	return contentUnsupported(kind)
}

// camelObject renames snake_case keys, which Google's own clients also send.
// Only the named children are followed: schemas and arguments are client data.
func camelObject(raw json.RawMessage, path ...string) json.RawMessage {
	var rows []json.RawMessage
	if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 && trimmed[0] == '[' && json.Unmarshal(raw, &rows) == nil {
		for i := range rows {
			rows[i] = camelObject(rows[i], path...)
		}
		encoded, err := encodeVerbatim(rows)
		if err != nil {
			return raw
		}
		return encoded
	}
	fields := decodeJSONObject(raw)
	if fields == nil {
		return raw
	}
	for key := range maps.Clone(fields) {
		camelField(fields, key)
	}
	if len(path) > 0 && fields[path[0]] != nil {
		fields[path[0]] = camelObject(fields[path[0]], path[1:]...)
	}
	encoded, err := encodeVerbatim(fields)
	if err != nil {
		return raw
	}
	return encoded
}

// camelField renames one key. If both spellings are present, the camelCase
// values win and the snake_case object fills in the rest.
func camelField(fields jsonObject, key string) {
	words := strings.Split(key, "_")
	for i, word := range words[1:] {
		if word != "" {
			words[i+1] = strings.ToUpper(word[:1]) + word[1:]
		}
	}
	name := strings.Join(words, "")
	raw, exists := fields[key]
	if name == key || !exists {
		return
	}
	delete(fields, key)
	current := fields[name]
	if !chatHasJSONValue(current) {
		fields[name] = raw
		return
	}
	merged, own := decodeJSONObject(camelObject(raw)), decodeJSONObject(camelObject(current))
	if merged == nil || own == nil {
		return
	}
	maps.Copy(merged, own)
	if encoded, err := encodeVerbatim(merged); err == nil {
		fields[name] = encoded
	}
}

func normalizeGeminiKeys(body jsonObject) {
	camelField(body, "generation_config")
	camelField(body, "tool_config")
	for key, path := range map[string]string{"generationConfig": "thinkingConfig", "toolConfig": "functionCallingConfig", "tools": "functionDeclarations"} {
		if raw := body[key]; chatHasJSONValue(raw) {
			body[key] = camelObject(raw, path)
		}
	}
}

func sanitizeGeminiTools(body jsonObject, omitted *omittedBuiltinTools) error {
	raw := body["tools"]
	if !chatHasJSONValue(raw) {
		return nil
	}
	var rows []jsonObject
	if json.Unmarshal(raw, &rows) != nil || slices.ContainsFunc(rows, func(row jsonObject) bool { return row == nil }) {
		return contentInvalid("tools must be an array of objects")
	}
	kept := make([]jsonObject, 0, len(rows))
	changed := false
	for _, tool := range rows {
		remaining := make(jsonObject)
		for key, value := range tool {
			if key == "functionDeclarations" {
				if chatHasJSONValue(value) {
					remaining[key] = value
				} else {
					changed = true
				}
				continue
			}
			changed = true
			omitted.add(key, geminiBuiltinDisplay(key))
		}
		if len(remaining) > 0 {
			kept = append(kept, remaining)
		}
	}
	if !changed {
		return nil
	}
	if len(kept) == 0 {
		delete(body, "tools")
		return nil
	}
	return compatibilitySet(body, "tools", kept)
}

func countGeminiFunctionDeclarations(body jsonObject) int {
	raw := body["tools"]
	if !chatHasJSONValue(raw) {
		return 0
	}
	var rows []jsonObject
	if json.Unmarshal(raw, &rows) != nil {
		return 0
	}
	count := 0
	for _, tool := range rows {
		var declarations []jsonObject
		if json.Unmarshal(tool["functionDeclarations"], &declarations) == nil {
			count += len(declarations)
		}
	}
	return count
}

func validateGeminiForcedBuiltins(body jsonObject, omitted *omittedBuiltinTools) error {
	config := decodeJSONObject(body["toolConfig"])
	if config == nil {
		return nil
	}
	calling := decodeJSONObject(config["functionCallingConfig"])
	if calling == nil {
		return nil
	}
	var allowed []string
	if raw := calling["allowedFunctionNames"]; chatHasJSONValue(raw) {
		_ = json.Unmarshal(raw, &allowed)
	}
	for _, name := range allowed {
		if display, ok := omitted.match(name); ok {
			return forcedBuiltinError(display)
		}
	}
	mode := strings.ToUpper(strings.TrimSpace(compatibilityString(calling["mode"])))
	if mode == "ANY" && len(allowed) == 0 && len(omitted.order) > 0 && countGeminiFunctionDeclarations(body) == 0 {
		return forcedBuiltinError(omitted.first())
	}
	return nil
}

func normalizeGeminiCallingMode(body jsonObject) error {
	config := decodeJSONObject(body["toolConfig"])
	if config == nil {
		return nil
	}
	calling := decodeJSONObject(config["functionCallingConfig"])
	if calling == nil {
		return nil
	}
	raw, exists := calling["mode"]
	if !exists || !chatHasJSONValue(raw) {
		return nil
	}
	var mode string
	if json.Unmarshal(raw, &mode) != nil {
		return failure("invalid_request", "toolConfig.functionCallingConfig.mode must be AUTO, ANY, NONE, VALIDATED, or MODE_UNSPECIFIED", 400)
	}
	mode = strings.ToUpper(strings.TrimSpace(mode))
	if mode == "" {
		return nil
	}
	switch mode {
	case "AUTO", "ANY", "NONE", "VALIDATED", "MODE_UNSPECIFIED":
	default:
		return failure("invalid_request", "toolConfig.functionCallingConfig.mode must be AUTO, ANY, NONE, VALIDATED, or MODE_UNSPECIFIED", 400)
	}
	if err := compatibilitySet(calling, "mode", mode); err != nil {
		return err
	}
	if err := compatibilitySet(config, "functionCallingConfig", calling); err != nil {
		return err
	}
	return compatibilitySet(body, "toolConfig", config)
}

func prepareGeminiContent(body jsonObject, native string) (toolNames, error) {
	if err := normalizeGeminiCallingMode(body); err != nil {
		return toolNames{}, err
	}
	for _, key := range []string{"systemInstruction", "system_instruction"} {
		raw := body[key]
		if !nonemptyChatValue(raw) {
			continue
		}
		system := decodeJSONObject(raw)
		if system == nil {
			return toolNames{}, contentInvalid("systemInstruction must be an object with text parts")
		}
		wrapSingleObject(system, "parts")
		err := rewriteObjects(system, "parts", func(part jsonObject) error {
			if !contentIsString(part["text"]) {
				return contentUnsupported("non-text-system-instruction")
			}
			return nil
		})
		if err != nil {
			return toolNames{}, err
		}
		if err := compatibilitySet(body, key, system); err != nil {
			return toolNames{}, err
		}
	}
	var omitted omittedBuiltinTools
	if err := sanitizeGeminiTools(body, &omitted); err != nil {
		return toolNames{}, err
	}
	if err := validateGeminiForcedBuiltins(body, &omitted); err != nil {
		return toolNames{}, err
	}
	var forward map[string]string
	var names toolNames
	rename := func(owner jsonObject) error {
		if safe, exists := forward[compatibilityString(owner["name"])]; exists {
			return compatibilitySet(owner, "name", safe)
		}
		return nil
	}
	if native == "claude" {
		var declared []string
		declarations := func(visit func(jsonObject) error) error {
			return rewriteObjects(body, "tools", func(tool jsonObject) error {
				return rewriteObjects(tool, "functionDeclarations", visit)
			})
		}
		err := declarations(func(function jsonObject) error {
			declared = append(declared, compatibilityString(function["name"]))
			return nil
		})
		if err != nil {
			return toolNames{}, err
		}
		var ok bool
		if forward, names, ok = fitToolNames(declared, messagesToolNameLimit); !ok {
			return toolNames{}, contentInvalid("Gemini function declarations must have distinct names")
		}
		if err := declarations(rename); err != nil {
			return toolNames{}, err
		}
		config := decodeJSONObject(body["toolConfig"])
		calling := decodeJSONObject(config["functionCallingConfig"])
		var allowed []string
		if json.Unmarshal(calling["allowedFunctionNames"], &allowed) == nil && len(allowed) > 0 {
			for i, name := range allowed {
				if safe, exists := forward[name]; exists {
					allowed[i] = safe
				}
			}
			if err := compatibilitySet(calling, "allowedFunctionNames", allowed); err != nil {
				return toolNames{}, err
			}
			if err := compatibilitySet(config, "functionCallingConfig", calling); err != nil {
				return toolNames{}, err
			}
			if err := compatibilitySet(body, "toolConfig", config); err != nil {
				return toolNames{}, err
			}
		}
	}
	wrapSingleObject(body, "contents")
	return names, rewriteObjects(body, "contents", func(content jsonObject) error {
		wrapSingleObject(content, "parts")
		return rewriteObjects(content, "parts", func(part jsonObject) error {
			for key, raw := range part {
				if !chatHasJSONValue(raw) {
					continue
				}
				child := decodeJSONObject(raw)
				switch key {
				case "text", "thought", "thoughtSignature", "thought_signature", "videoMetadata", "video_metadata", "mediaResolution", "media_resolution", "partMetadata", "part_metadata", "extra_content":
					continue
				case "inlineData", "inline_data":
					if compatibilityString(child["data"]) == "" || !geminiMediaSupported(child) {
						return contentUnsupported(key)
					}
				case "fileData", "file_data":
					if compatibilityString(child["fileUri"])+compatibilityString(child["file_uri"]) == "" || !geminiMediaSupported(child) {
						return contentUnsupported(key)
					}
				case "functionCall", "function_call", "functionResponse", "function_response":
					if child == nil {
						return contentInvalid("Gemini function parts must be objects")
					}
					if nonemptyChatValue(child["parts"]) {
						return contentUnsupported("functionResponse-media")
					}
					if err := keepGeminiResponse(child, native); err != nil {
						return err
					}
					if err := rename(child); err != nil {
						return err
					}
					if err := compatibilitySet(part, key, child); err != nil {
						return err
					}
				default:
					return contentUnsupported(key)
				}
			}
			return nil
		})
	})
}

func geminiMediaSupported(media jsonObject) bool {
	kind := compatibilityString(media["mimeType"])
	if kind == "" {
		kind = compatibilityString(media["mime_type"])
	}
	kind = strings.ToLower(kind)
	return strings.HasPrefix(kind, "image/") || strings.HasPrefix(kind, "application/") || strings.HasPrefix(kind, "text/")
}

// keepGeminiResponse protects function results with several fields. The SDK
// forwards only result (Messages) or content (Chat) and loses the others.
func keepGeminiResponse(function jsonObject, native string) error {
	response := decodeJSONObject(function["response"])
	key := "content"
	if native == "claude" {
		key = "result"
	}
	if _, exists := response[key]; !exists || len(response) == 1 {
		return nil
	}
	wrapped := map[string]any{key: function["response"]}
	if native == "claude" {
		wrapped[key] = string(function["response"])
	}
	return compatibilitySet(function, "response", wrapped)
}
