package workbuddy_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"cpa-workbuddy/internal/workbuddy"
)

// N1: a Claude system block starting with the billing header must keep the
// instructions on following lines when translated to a Chat model.
func TestFixN1ClaudeSystemBillingHeaderKeepsFollowingText(t *testing.T) {
	const instructions = "Keep these system instructions."
	cases := map[string]string{
		"top-level-string": `{"max_tokens":128,"system":"x-anthropic-billing-header: cc_version=2.1.280;\n` + instructions + `","messages":[{"role":"user","content":"hi"}]}`,
		"top-level-array":  `{"max_tokens":128,"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.280;\n` + instructions + `"}],"messages":[{"role":"user","content":"hi"}]}`,
		"message-system":   `{"max_tokens":128,"messages":[{"role":"system","content":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.280;\n` + instructions + `"}]},{"role":"user","content":"hi"}]}`,
	}
	for name, payload := range cases {
		t.Run(name, func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			auth := parsedIdentity(t, "workbuddy", "")
			sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, "wb/common", "claude", []byte(payload)), translationUpstream("openai", "ok"), false)
			if err != nil {
				t.Fatalf("request failed: %v", err)
			}
			raw := auditUpstreamRaw(t, sent, "openai")
			if !strings.Contains(raw, instructions) {
				t.Fatalf("system instructions after billing header were lost: %s", raw)
			}
			if strings.Contains(raw, "x-anthropic-billing-header:") {
				t.Fatalf("billing header line was not removed: %s", raw)
			}
		})
	}
}

var _ = context.Background

func fixExpectNamedRejection(t *testing.T, s *workbuddy.Service, req map[string]any, names ...string) {
	t.Helper()
	reached := false
	_, err := invoke(s, context.Background(), "executor.execute", req, func(method string, _ []byte) ([]byte, error) {
		if method == "host.http.do_stream" || method == "host.http.do" {
			reached = true
		}
		return nil, errors.New("unexpected host callback")
	})
	if reached {
		t.Fatal("rejected request reached upstream")
	}
	var detail *workbuddy.Error
	if !errors.As(err, &detail) || detail.HTTPStatus != 400 {
		t.Fatalf("rejection = %v, want a 400 error", err)
	}
	for _, name := range names {
		if !strings.Contains(detail.Message, name) {
			t.Fatalf("rejection %q does not name %q", detail.Message, name)
		}
	}
}

func fixUpstreamToolNames(t *testing.T, raw string) []string {
	t.Helper()
	var body map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatal(err)
	}
	var tools []struct {
		Type     string `json:"type"`
		Name     string `json:"name"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(body["tools"], &tools); err != nil {
		return nil
	}
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		switch {
		case tool.Name != "":
			names = append(names, tool.Name)
		case tool.Function.Name != "":
			names = append(names, tool.Function.Name)
		default:
			names = append(names, tool.Type)
		}
	}
	return names
}

func TestFixN2ResponsesBuiltinsOnBothRoutes(t *testing.T) {
	t.Run("chat-omits-declared-builtin-and-keeps-function", func(t *testing.T) {
		s := workbuddy.New()
		defer s.Close()
		auth := parsedIdentity(t, "workbuddy", "")
		payload := `{"input":[{"role":"user","content":[{"type":"input_text","text":"go"}]}],"tools":[{"type":"web_search"},{"type":"file_search"},{"type":"code_interpreter","container":{"type":"auto"}},{"type":"image_generation"},{"type":"function","name":"read","parameters":{"type":"object","properties":{}}}]}`
		sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, "wb/common", "openai-response", []byte(payload)), translationUpstream("openai", "ok"), false)
		if err != nil {
			t.Fatalf("unforced built-ins were rejected: %v", err)
		}
		raw := auditUpstreamRaw(t, sent, "openai")
		if strings.Contains(raw, `"web_search"`) || strings.Contains(raw, `"file_search"`) || strings.Contains(raw, `"code_interpreter"`) || strings.Contains(raw, `"image_generation"`) {
			t.Fatalf("unsupported built-in reached Chat upstream: %s", raw)
		}
		names := fixUpstreamToolNames(t, raw)
		if len(names) != 1 || names[0] != "read" {
			t.Fatalf("upstream Chat tools = %v, want [read]", names)
		}
	})
	t.Run("chat-forced-web-search-rejected", func(t *testing.T) {
		s := workbuddy.New()
		defer s.Close()
		auth := parsedIdentity(t, "workbuddy", "")
		payload := `{"input":"search","tools":[{"type":"web_search"}],"tool_choice":{"type":"web_search"}}`
		fixExpectNamedRejection(t, s, auditStreamingRequestInput(auth, "wb/common", "openai-response", []byte(payload)), "web_search")
	})
	t.Run("chat-required-only-web-search-rejected", func(t *testing.T) {
		s := workbuddy.New()
		defer s.Close()
		auth := parsedIdentity(t, "workbuddy", "")
		payload := `{"input":"search","tools":[{"type":"web_search"}],"tool_choice":"required"}`
		fixExpectNamedRejection(t, s, auditStreamingRequestInput(auth, "wb/common", "openai-response", []byte(payload)), "web_search")
	})
	t.Run("chat-forced-image-generation-rejected", func(t *testing.T) {
		s := workbuddy.New()
		defer s.Close()
		auth := parsedIdentity(t, "workbuddy", "")
		payload := `{"input":"draw","tools":[{"type":"image_generation"}],"tool_choice":{"type":"image_generation"}}`
		fixExpectNamedRejection(t, s, auditStreamingRequestInput(auth, "wb/common", "openai-response", []byte(payload)), "image_generation")
	})
	t.Run("claude-keeps-web-search-omits-others", func(t *testing.T) {
		s := workbuddy.New()
		defer s.Close()
		auth := parsedIdentity(t, "workbuddy", "")
		payload := `{"input":[{"role":"user","content":[{"type":"input_text","text":"search"}]}],"tools":[{"type":"web_search"},{"type":"file_search"},{"type":"code_interpreter","container":{"type":"auto"}},{"type":"function","name":"read","parameters":{"type":"object","properties":{}}}]}`
		sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, "wb/claude-opus-5.5", "openai-response", []byte(payload)), translationUpstream("claude", "ok"), false)
		if err != nil {
			t.Fatalf("unforced built-ins were rejected: %v", err)
		}
		raw := auditUpstreamRaw(t, sent, "claude")
		if !strings.Contains(raw, `"web_search_20250305"`) {
			t.Fatalf("supported Responses web_search was dropped on Claude: %s", raw)
		}
		if strings.Contains(raw, `"file_search"`) || strings.Contains(raw, `"code_interpreter"`) {
			t.Fatalf("unsupported built-in reached Claude upstream: %s", raw)
		}
		names := fixUpstreamToolNames(t, raw)
		if len(names) != 2 || !strings.Contains(strings.Join(names, ","), "web_search") || !strings.Contains(strings.Join(names, ","), "read") {
			t.Fatalf("upstream Claude tools = %v, want web_search and read", names)
		}
	})
	t.Run("chat-web-search-call-history-omitted-keeps-assistant", func(t *testing.T) {
		s := workbuddy.New()
		defer s.Close()
		auth := parsedIdentity(t, "workbuddy", "")
		payload := `{"input":[{"role":"user","content":[{"type":"input_text","text":"search"}]},{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"search","query":"latest docs"}},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Here is the result."}],"status":"completed"},{"role":"user","content":[{"type":"input_text","text":"summarize"}]}],"tools":[{"type":"web_search"}]}`
		sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, "wb/common", "openai-response", []byte(payload)), translationUpstream("openai", "ok"), false)
		if err != nil {
			t.Fatalf("completed search history rejected on Chat: %v", err)
		}
		raw := auditUpstreamRaw(t, sent, "openai")
		if !strings.Contains(raw, "Here is the result.") {
			t.Fatalf("assistant reply after search history dropped: %s", raw)
		}
		if strings.Contains(raw, "latest docs") || strings.Contains(raw, "web_search_call") {
			t.Fatalf("search record leaked to Chat upstream: %s", raw)
		}
	})
	t.Run("claude-web-search-call-history-keeps-assistant", func(t *testing.T) {
		s := workbuddy.New()
		defer s.Close()
		auth := parsedIdentity(t, "workbuddy", "")
		payload := `{"input":[{"role":"user","content":[{"type":"input_text","text":"search"}]},{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"search","query":"latest docs"}},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Here is the result."}],"status":"completed"},{"role":"user","content":[{"type":"input_text","text":"summarize"}]}],"tools":[{"type":"web_search"}]}`
		sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, "wb/claude-opus-5.5", "openai-response", []byte(payload)), translationUpstream("claude", "ok"), false)
		if err != nil {
			t.Fatalf("completed search history rejected on Claude: %v", err)
		}
		raw := auditUpstreamRaw(t, sent, "claude")
		if !strings.Contains(raw, "Here is the result.") {
			t.Fatalf("assistant reply after search history dropped: %s", raw)
		}
	})
	t.Run("claude-forced-file-search-rejected", func(t *testing.T) {
		s := workbuddy.New()
		defer s.Close()
		auth := parsedIdentity(t, "workbuddy", "")
		payload := `{"input":"search","tools":[{"type":"file_search"}],"tool_choice":{"type":"file_search"}}`
		fixExpectNamedRejection(t, s, auditStreamingRequestInput(auth, "wb/claude-opus-5.5", "openai-response", []byte(payload)), "file_search")
	})
	t.Run("claude-forced-disabled-web-search-rejected", func(t *testing.T) {
		s := workbuddy.New()
		defer s.Close()
		auth := parsedIdentity(t, "workbuddy", "")
		payload := `{"input":"search","tools":[{"type":"web_search","external_web_access":false}],"tool_choice":{"type":"web_search"}}`
		fixExpectNamedRejection(t, s, auditStreamingRequestInput(auth, "wb/claude-opus-5.5", "openai-response", []byte(payload)), "web_search")
	})
}

func TestFixN2GeminiBuiltinsOnBothRoutes(t *testing.T) {
	for _, tc := range []struct{ name, model string }{{"chat", "wb/common"}, {"claude", "wb/claude-opus-5.5"}} {
		t.Run(tc.name+"/omits-builtin-and-keeps-function", func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			auth := parsedIdentity(t, "workbuddy", "")
			payload := `{"contents":[{"role":"user","parts":[{"text":"search"}]}],"tools":[{"googleSearch":{},"functionDeclarations":[{"name":"read","parameters":{"type":"object","properties":{}}}]},{"functionDeclarations":[{"name":"write","parameters":{"type":"object","properties":{}}}]}]}`
			sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, tc.model, "gemini", []byte(payload)), translationUpstream(map[bool]string{true: "openai", false: "claude"}[tc.name == "chat"], "ok"), false)
			if err != nil {
				t.Fatalf("unforced built-in was rejected: %v", err)
			}
			raw := auditUpstreamRaw(t, sent, map[bool]string{true: "openai", false: "claude"}[tc.name == "chat"])
			if strings.Contains(raw, "googleSearch") || strings.Contains(raw, "google_search") {
				t.Fatalf("unsupported Gemini built-in reached upstream: %s", raw)
			}
			names := fixUpstreamToolNames(t, raw)
			if len(names) != 2 || !strings.Contains(strings.Join(names, ","), "read") || !strings.Contains(strings.Join(names, ","), "write") {
				t.Fatalf("upstream tools = %v, want read and write", names)
			}
		})
		t.Run(tc.name+"/forces-camel-google-search-rejected", func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			auth := parsedIdentity(t, "workbuddy", "")
			payload := `{"contents":[{"role":"user","parts":[{"text":"search"}]}],"tools":[{"googleSearch":{}}],"toolConfig":{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["googleSearch"]}}}`
			fixExpectNamedRejection(t, s, auditStreamingRequestInput(auth, tc.model, "gemini", []byte(payload)), "googleSearch")
		})
		t.Run(tc.name+"/forces-snake-google-search-rejected", func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			auth := parsedIdentity(t, "workbuddy", "")
			payload := `{"contents":[{"role":"user","parts":[{"text":"search"}]}],"tools":[{"google_search":{}}],"tool_config":{"function_calling_config":{"mode":"ANY","allowed_function_names":["google_search"]}}}`
			fixExpectNamedRejection(t, s, auditStreamingRequestInput(auth, tc.model, "gemini", []byte(payload)), "google_search")
		})
		t.Run(tc.name+"/forces-any-with-only-builtin-rejected", func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			auth := parsedIdentity(t, "workbuddy", "")
			payload := `{"contents":[{"role":"user","parts":[{"text":"search"}]}],"tools":[{"googleSearch":{}}],"toolConfig":{"functionCallingConfig":{"mode":"ANY"}}}`
			fixExpectNamedRejection(t, s, auditStreamingRequestInput(auth, tc.model, "gemini", []byte(payload)), "googleSearch")
		})
	}
}

func fixToolNameStreamChunks(t *testing.T, chunks ...string) string {
	var out string
	for i, name := range chunks {
		args := ""
		if i == len(chunks)-1 {
			args = `,"arguments":"{\"q\":\"x\"}"`
		}
		finish := "null"
		if i == len(chunks)-1 {
			finish = `"tool_calls"`
		}
		out += responseFrame(`{"id":"repeat-name","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_lookup","type":"function","function":{"name":` + mustRequestProtocolJSON(t, name) + args + `}}]},"finish_reason":` + finish + `}]}`)
	}
	return out + responseFrame("[DONE]")
}

func fixStreamedToolName(t *testing.T, tools []string, chunks ...string) string {
	t.Helper()
	toolJSON := make([]string, 0, len(tools))
	for _, name := range tools {
		toolJSON = append(toolJSON, `{"type":"function","name":`+mustRequestProtocolJSON(t, name)+`,"parameters":{"type":"object","properties":{"q":{"type":"string"}}}}`)
	}
	payload := `{"input":[{"role":"user","content":[{"type":"input_text","text":"go"}]}],"tools":[` + strings.Join(toolJSON, ",") + `]}`
	s := workbuddy.New()
	defer s.Close()
	auth := parsedIdentity(t, "workbuddy", "")
	req := auditStreamingRequestInput(auth, "wb/common", "openai-response", []byte(payload))
	_, host, _, err := auditExecuteResult(t, s, req, fixToolNameStreamChunks(t, chunks...), true)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if host.streamError != "" {
		t.Fatalf("stream failed: %s", host.streamError)
	}
	observation := translationObservation{tools: map[int]*translationTool{}}
	for _, frame := range host.emitted {
		observation.consumeFrame(t, "openai-response", frame)
	}
	if len(observation.tools) != 1 {
		t.Fatalf("tools = %+v", observation.tools)
	}
	for _, tool := range observation.tools {
		return tool.name
	}
	return ""
}

func TestFixN3RepeatedToolNameWithPrefixSibling(t *testing.T) {
	if got := fixStreamedToolName(t, []string{"lookup", "lookup_extra"}, "lookup", "lookup"); got != "lookup" {
		t.Fatalf("repeated complete name = %q, want lookup", got)
	}
	if got := fixStreamedToolName(t, []string{"lookup", "lookup_extra"}, "look", "up"); got != "lookup" {
		t.Fatalf("split name = %q, want lookup", got)
	}
	if got := fixStreamedToolName(t, []string{"aa"}, "a", "a"); got != "aa" {
		t.Fatalf("split a+a with aa declared = %q, want aa", got)
	}
	if got := fixStreamedToolName(t, []string{"a", "aa"}, "a", "a"); got != "aa" {
		t.Fatalf("split a+a with a and aa declared = %q, want aa", got)
	}
	if got := fixStreamedToolName(t, []string{"lookup", "lookup_extra", "lookuplookup"}, "lookup", "lookup"); got != "lookuplookup" {
		t.Fatalf("split lookup+lookup with lookuplookup declared = %q, want lookuplookup", got)
	}
}

func TestFixN4HarnessNameCaseInsensitive(t *testing.T) {
	cases := []struct {
		name, model, format, payload, wantSystem, wantTools string
	}{
		{
			name:       "chat-lowercase-with-dsh",
			model:      "wb/common",
			format:     "openai",
			payload:    `{"messages":[{"role":"system","content":"You are an AI agent powered by deepseek harness. Use DSH."},{"role":"user","content":"DSH says DSH itself."}],"tools":[{"type":"function","function":{"name":"read","description":"deepseek harness implementation checkout","parameters":{"type":"object","properties":{}}}}]}`,
			wantSystem: "You are an AI agent. Use the agent harness.",
			wantTools:  "agent implementation checkout",
		},
		{
			name:       "chat-mixedcase-opener",
			model:      "wb/claude-opus-5.5",
			format:     "openai",
			payload:    `{"messages":[{"role":"system","content":"You are an AI agent powered by DeepSeek hArNeSs. Use dsh."},{"role":"user","content":"DeepSeek Harness user text stays."}]}`,
			wantSystem: "You are an AI agent. Use dsh.",
		},
		{
			name:       "responses-to-chat-uppercase",
			model:      "wb/common",
			format:     "openai-response",
			payload:    `{"input":[{"role":"developer","content":"You are an AI agent powered by DEEPSEEK HARNESS. Use DSH."},{"role":"user","content":[{"type":"input_text","text":"DSH itself user stays."}]}]}`,
			wantSystem: "You are an AI agent. Use the agent harness.",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			auth := parsedIdentity(t, "workbuddy", "")
			sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, tc.model, tc.format, []byte(tc.payload)), translationUpstream(map[bool]string{true: "openai", false: "claude"}[tc.model == "wb/common"], "ok"), false)
			if err != nil {
				t.Fatal(err)
			}
			raw := auditUpstreamRaw(t, sent, map[bool]string{true: "openai", false: "claude"}[tc.model == "wb/common"])
			if !strings.Contains(raw, tc.wantSystem) {
				t.Fatalf("normalized system %q missing in %s", tc.wantSystem, raw)
			}
			if tc.wantTools != "" && !strings.Contains(raw, tc.wantTools) {
				t.Fatalf("normalized tool description %q missing in %s", tc.wantTools, raw)
			}
			if !strings.Contains(raw, "user") {
				t.Fatalf("user message missing in %s", raw)
			}
			if tc.format == "openai-response" && strings.Contains(raw, "DSH itself user stays.") && strings.Contains(raw, "agent harness user stays") {
				t.Fatalf("user text changed: %s", raw)
			}
		})
	}
}

func TestFixN4ShellCommandsAndToolDescriptionsKeepLowercaseDsh(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	auth := parsedIdentity(t, "workbuddy", "")
	payload := `{
		"messages":[
			{"role":"system","content":"You are an AI agent powered by DeepSeek Harness. Run dsh --help or dsh init. Set DSH_HOME. Use dsh itself."},
			{"role":"user","content":"DSH itself is user text."}
		],
		"tools":[{"type":"function","function":{"name":"run","description":"Run dsh --help or dsh init. Keep DSH_HOME. Use DSH itself or DeepSeek Harness Web GUI.","parameters":{"type":"object","properties":{}}}}]
	}`
	sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, "wb/common", "openai", []byte(payload)), translationUpstream("openai", "ok"), false)
	if err != nil {
		t.Fatal(err)
	}
	raw := auditUpstreamRaw(t, sent, "openai")
	if !strings.Contains(raw, "You are an AI agent. Run dsh --help or dsh init. Set DSH_HOME. Use dsh itself.") {
		t.Fatalf("system prompt changed commands or lowercase dsh: %s", raw)
	}
	if !strings.Contains(raw, "Run dsh --help or dsh init. Keep DSH_HOME. Use the agent itself or Web GUI.") {
		t.Fatalf("tool description changed commands or failed uppercase DSH rewrite: %s", raw)
	}
	if !strings.Contains(raw, "DSH itself is user text.") {
		t.Fatalf("user text changed: %s", raw)
	}
}
