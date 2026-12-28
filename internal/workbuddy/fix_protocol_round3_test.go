package workbuddy_test

import (
	"encoding/json"
	"strings"
	"testing"

	"cpa-workbuddy/internal/workbuddy"
)

func fixDecodeClaudeSystemText(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	if raw == nil || string(raw) == "null" {
		return ""
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err != nil {
		var text string
		if json.Unmarshal(raw, &text) != nil {
			t.Fatalf("unexpected system shape: %s", raw)
		}
		return text
	}
	var out strings.Builder
	for _, block := range blocks {
		if block.Type != "text" {
			continue
		}
		if out.Len() > 0 {
			out.WriteString("\n")
		}
		out.WriteString(block.Text)
	}
	return out.String()
}

func TestFixF1GeminiSystemInstructionBecomesClaudeSystem(t *testing.T) {
	const instruction = "You are Gemini CLI."
	for _, key := range []string{"systemInstruction", "system_instruction"} {
		t.Run(key, func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			auth, _ := discoverChatCapabilities(t, "workbuddy", "fix-f1-"+key, `{"agents":[{"name":"cli","models":["claude-opus-5.5"]}],"models":[{"id":"claude-opus-5.5","reasoning":{"supportedEfforts":["high","max"],"defaultEffort":"high","canDisableThinking":true}}]}`)
			// The real first user message equals the system instruction and must stay a user turn.
			payload := `{"` + key + `":{"role":"user","parts":[{"thought":true,"text":"hidden"},{"text":"` + instruction + `"}]},"contents":[{"role":"user","parts":[{"text":"` + instruction + `"}]},{"role":"model","parts":[{"text":"ok"}]}],"generationConfig":{"maxOutputTokens":2048,"thinkingConfig":{"includeThoughts":true,"thinkingBudget":16000}}}`
			sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, "wb/claude-opus-5.5", "gemini", []byte(payload)), translationUpstream("claude", "ok"), false)
			if err != nil {
				t.Fatalf("execute: %v", err)
			}
			body := messagesRequestBody(t, sent)
			if got := fixDecodeClaudeSystemText(t, body["system"]); got != instruction {
				t.Fatalf("Claude system = %q, want %q; body=%s", got, instruction, sent.Body)
			}
			var messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			}
			if err := json.Unmarshal(body["messages"], &messages); err != nil {
				t.Fatal(err)
			}
			if len(messages) != 2 || messages[0].Role != "user" || messages[1].Role != "assistant" {
				t.Fatalf("messages = %s, want real user and assistant only", body["messages"])
			}
			if got := fixDecodeClaudeSystemText(t, messages[0].Content); got != instruction {
				t.Fatalf("first user message changed: %q, want %q", got, instruction)
			}
			var thinking struct {
				Type   string `json:"type"`
				Budget int    `json:"budget_tokens"`
			}
			if err := json.Unmarshal(body["thinking"], &thinking); err != nil {
				t.Fatalf("thinking missing: %s", body["thinking"])
			}
			if thinking.Type != "enabled" || thinking.Budget != 2047 {
				t.Fatalf("thinking = %+v, want enabled budget capped at 2047", thinking)
			}
		})
	}
}

func TestFixF1GeminiSystemCompatibilityApplies(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	auth := parsedIdentity(t, "workbuddy", "")
	payload := `{"systemInstruction":{"parts":[{"text":"You are an AI agent powered by DeepSeek Harness. Use DSH."}]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
	sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, "wb/claude-opus-5.5", "gemini", []byte(payload)), translationUpstream("claude", "ok"), false)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	body := messagesRequestBody(t, sent)
	if got := fixDecodeClaudeSystemText(t, body["system"]); got != "You are an AI agent. Use the agent harness." {
		t.Fatalf("normalized Claude system = %q", got)
	}
}

func TestFixF2ClaudeSamplingReachesChat(t *testing.T) {
	cases := []struct {
		name, fields string
		wantTemp     string
		wantTopP     string
		wantTopK     string
	}{
		{"all", `"temperature":0.4,"top_p":0.8,"top_k":20`, "0.4", "0.8", "20"},
		{"top-p-and-k", `"temperature":1,"top_p":0.8,"top_k":20`, "1", "0.8", "20"},
		{"top-k-only", `"top_k":20`, "", "", "20"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			auth := parsedIdentity(t, "workbuddy", "")
			payload := `{"max_tokens":1024,` + tc.fields + `,"messages":[{"role":"user","content":"hi"}]}`
			sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, "wb/common", "claude", []byte(payload)), translationUpstream("openai", "ok"), false)
			if err != nil {
				t.Fatalf("execute: %v", err)
			}
			body := requestProtocolBody(t, sent)
			if tc.wantTemp != "" && string(body["temperature"]) != tc.wantTemp {
				t.Fatalf("temperature = %s, want %s", body["temperature"], tc.wantTemp)
			}
			if got := string(body["top_p"]); got != tc.wantTopP {
				t.Fatalf("top_p = %s, want %s", body["top_p"], tc.wantTopP)
			}
			if string(body["top_k"]) != tc.wantTopK {
				t.Fatalf("top_k = %s, want %s", body["top_k"], tc.wantTopK)
			}
		})
	}
}

func TestFixF3ForcedWebSearchOnClaude(t *testing.T) {
	cases := []struct {
		name, tools, choice, wantName string
	}{
		{"default", `[{"type":"web_search"}]`, `{"type":"web_search"}`, "web_search"},
		{"named", `[{"type":"web_search","name":"mysearch"}]`, `{"type":"web_search","name":"mysearch"}`, "mysearch"},
		{"named-declaration-default-choice", `[{"type":"web_search","name":"mysearch"}]`, `{"type":"web_search"}`, "mysearch"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			auth := parsedIdentity(t, "workbuddy", "")
			payload := `{"input":"search","tools":` + tc.tools + `,"tool_choice":` + tc.choice + `}`
			sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, "wb/claude-opus-5.5", "openai-response", []byte(payload)), translationUpstream("claude", "ok"), false)
			if err != nil {
				t.Fatalf("execute: %v", err)
			}
			body := messagesRequestBody(t, sent)
			var choice struct {
				Type string `json:"type"`
				Name string `json:"name"`
			}
			if err := json.Unmarshal(body["tool_choice"], &choice); err != nil {
				t.Fatalf("tool_choice missing: %s", body["tool_choice"])
			}
			if choice.Type != "tool" || choice.Name != tc.wantName {
				t.Fatalf("tool_choice = %s, want type=tool name=%s", body["tool_choice"], tc.wantName)
			}
			if !strings.Contains(string(body["tools"]), `"type":"web_search_20250305"`) || !strings.Contains(string(body["tools"]), `"name":"`+tc.wantName+`"`) {
				t.Fatalf("declared server tool missing: %s", body["tools"])
			}
		})
	}
	t.Run("undeclared-rejected", func(t *testing.T) {
		s := workbuddy.New()
		defer s.Close()
		auth := parsedIdentity(t, "workbuddy", "")
		payload := `{"input":"search","tool_choice":{"type":"web_search"}}`
		fixExpectNamedRejection(t, s, auditStreamingRequestInput(auth, "wb/claude-opus-5.5", "openai-response", []byte(payload)), "web_search")
	})
}

func fixNativeChatToolFrames(t *testing.T, tools []string, chunks ...string) []string {
	t.Helper()
	toolJSON := make([]string, 0, len(tools))
	for _, name := range tools {
		toolJSON = append(toolJSON, `{"type":"function","function":{"name":`+mustRequestProtocolJSON(t, name)+`,"parameters":{"type":"object","properties":{"q":{"type":"string"}}}}}`)
	}
	payload := `{"messages":[{"role":"user","content":"go"}],"tools":[` + strings.Join(toolJSON, ",") + `]}`
	s := workbuddy.New()
	defer s.Close()
	auth := parsedIdentity(t, "workbuddy", "")
	req := auditStreamingRequestInput(auth, "wb/common", "openai", []byte(payload))
	_, host, _, err := auditExecuteResult(t, s, req, fixToolNameStreamChunks(t, chunks...), true)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if host.streamError != "" {
		t.Fatalf("stream failed: %s", host.streamError)
	}
	names := make([]string, 0, len(host.emitted))
	for _, frame := range host.emitted {
		line := strings.TrimSpace(string(frame))
		if line == "data: [DONE]" {
			continue
		}
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			t.Fatalf("unexpected SSE frame: %q", frame)
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					ToolCalls []struct {
						Function struct {
							Name *string `json:"name"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			t.Fatalf("frame JSON: %v: %s", err, data)
		}
		if len(chunk.Choices) == 0 || len(chunk.Choices[0].Delta.ToolCalls) == 0 {
			t.Fatalf("frame missing tool call: %s", data)
		}
		fn := chunk.Choices[0].Delta.ToolCalls[0].Function
		if fn.Name == nil {
			names = append(names, "<absent>")
		} else {
			names = append(names, *fn.Name)
		}
	}
	return names
}

func fixJoinNativeChatNames(t *testing.T, tools []string, chunks ...string) string {
	t.Helper()
	frames := fixNativeChatToolFrames(t, tools, chunks...)
	var joined strings.Builder
	for _, name := range frames {
		if name != "<absent>" {
			joined.WriteString(name)
		}
	}
	return joined.String()
}

func TestFixF4RepeatedCompleteToolNameOnNativeChat(t *testing.T) {
	if got := fixJoinNativeChatNames(t, []string{"lookup", "lookup_extra"}, "lookup", "lookup"); got != "lookup" {
		t.Fatalf("repeated complete name = %q, want lookup", got)
	}
	frames := fixNativeChatToolFrames(t, []string{"lookup", "lookup_extra"}, "lookup", "lookup")
	if len(frames) != 2 || frames[0] != "lookup" || frames[1] != "<absent>" {
		t.Fatalf("frames = %v, want first name lookup and repeated name omitted", frames)
	}
	if got := fixJoinNativeChatNames(t, []string{"lookup", "lookup_extra"}, "look", "up"); got != "lookup" {
		t.Fatalf("split name = %q, want lookup", got)
	}
	frames = fixNativeChatToolFrames(t, []string{"lookup", "lookup_extra"}, "look", "up")
	if len(frames) != 2 || frames[0] != "look" || frames[1] != "up" {
		t.Fatalf("split frames = %v, want look and up unchanged", frames)
	}
	frames = fixNativeChatToolFrames(t, []string{"lookup"}, "lookup")
	if len(frames) != 1 || frames[0] != "lookup" {
		t.Fatalf("ordinary name frames = %v, want lookup once", frames)
	}
	if got := fixJoinNativeChatNames(t, []string{"a", "aa"}, "a", "a"); got != "aa" {
		t.Fatalf("split a+a with a and aa declared = %q, want aa", got)
	}
}

func TestFixF5NamespaceBuiltinsOmittedAndForcedRejected(t *testing.T) {
	for _, tc := range []struct {
		name, model, native, builtin, choice string
	}{
		{"chat-shell", "wb/common", "openai", `{"type":"shell","environment":{"type":"local"}}`, "shell"},
		{"claude-web-search", "wb/claude-opus-5.5", "claude", `{"type":"web_search"}`, "web_search"},
	} {
		t.Run(tc.name+"/optional-omitted", func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			auth := parsedIdentity(t, "workbuddy", "")
			payload := `{"input":[{"role":"user","content":[{"type":"input_text","text":"run"}]}],"tools":[{"type":"namespace","name":"ns","tools":[` + tc.builtin + `,{"type":"function","name":"_list","parameters":{"type":"object","properties":{}}}]}]}`
			sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, tc.model, "openai-response", []byte(payload)), translationUpstream(tc.native, "ok"), false)
			if err != nil {
				t.Fatalf("unforced namespace request rejected: %v", err)
			}
			raw := auditUpstreamRaw(t, sent, tc.native)
			if strings.Contains(raw, `"environment"`) || strings.Contains(raw, `"shell"`) || strings.Contains(raw, `"web_search"`) {
				t.Fatalf("nested built-in reached upstream: %s", raw)
			}
			if !strings.Contains(raw, "_list") {
				t.Fatalf("nested function child was lost: %s", raw)
			}
		})
		t.Run(tc.name+"/forced-rejected", func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			auth := parsedIdentity(t, "workbuddy", "")
			payload := `{"input":"run","tools":[{"type":"namespace","name":"ns","tools":[` + tc.builtin + `]}],"tool_choice":{"type":"` + tc.choice + `"}}`
			fixExpectNamedRejection(t, s, auditStreamingRequestInput(auth, tc.model, "openai-response", []byte(payload)), tc.choice)
		})
		t.Run(tc.name+"/namespace-only-builtin-dropped", func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			auth := parsedIdentity(t, "workbuddy", "")
			payload := `{"input":"run","tools":[{"type":"namespace","name":"ns","tools":[` + tc.builtin + `]}]}`
			sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, tc.model, "openai-response", []byte(payload)), translationUpstream(tc.native, "ok"), false)
			if err != nil {
				t.Fatalf("unforced namespace request rejected: %v", err)
			}
			body := auditUpstreamRaw(t, sent, tc.native)
			if tc.native == "openai" && strings.Contains(body, `"tools"`) {
				t.Fatalf("empty namespace tools leaked: %s", body)
			}
		})
	}
}
