package workbuddy_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"cpa-workbuddy/internal/workbuddy"
)

func auditStreamingRequestInput(auth workbuddy.AuthData, model, format string, payload []byte) map[string]any {
	req := requestProtocolInput(auth, model, payload)
	req["Format"], req["SourceFormat"] = format, format
	req["host_callback_id"] = "response-callback"
	req["stream_id"] = "response-downstream"
	return req
}

func auditExecuteResult(t *testing.T, s *workbuddy.Service, req map[string]any, upstream string, streaming bool) (httpRequest, *responseStreamHost, []byte, error) {
	t.Helper()
	h := &responseStreamHost{chunks: responseChunks(upstream, 7), closed: make(chan struct{})}
	var sent httpRequest
	calls := 0
	call := func(method string, raw []byte) ([]byte, error) {
		if method == "host.http.do_stream" {
			calls++
			if err := json.Unmarshal(raw, &sent); err != nil {
				return nil, err
			}
		}
		return h.call(method, raw)
	}
	method := "executor.execute"
	if streaming {
		method = "executor.execute_stream"
	}
	result, err := invoke(s, context.Background(), method, req, call)
	if streaming && err == nil {
		select {
		case <-h.closed:
		case <-time.After(10 * time.Second):
			t.Fatal("audit translated stream did not close")
		}
	}
	if err == nil && calls != 1 {
		t.Fatalf("upstream calls = %d, want 1", calls)
	}
	var payload []byte
	if err == nil && !streaming {
		response, ok := result.(workbuddy.ExecutorResponse)
		if !ok {
			t.Fatalf("non-stream result type = %T", result)
		}
		payload = response.Payload
	}
	return sent, h, payload, err
}

func auditExecute(t *testing.T, s *workbuddy.Service, req map[string]any, upstream string, streaming bool) (httpRequest, *responseStreamHost, error) {
	t.Helper()
	sent, h, _, err := auditExecuteResult(t, s, req, upstream, streaming)
	return sent, h, err
}

func auditUpstreamRaw(t *testing.T, req httpRequest, native string) string {
	t.Helper()
	if native == "claude" {
		return string(req.Body)
	}
	body := requestProtocolBody(t, req)
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func auditExpectUnsupported(t *testing.T, s *workbuddy.Service, req map[string]any) {
	t.Helper()
	_, err := invoke(s, context.Background(), "executor.execute", req, func(method string, _ []byte) ([]byte, error) {
		if method == "host.http.do_stream" || method == "host.http.do" {
			t.Error("invalid request reached upstream")
		}
		return nil, errors.New("unexpected callback")
	})
	var detail *workbuddy.Error
	if !errors.As(err, &detail) || detail.HTTPStatus != 400 || detail.Code != "unsupported_feature" && detail.Code != "invalid_request" {
		t.Fatalf("rejection = %v, want a clear 400", err)
	}
}

// Finding 1: text after x-anthropic-billing-header: must reach the model
// unchanged in user messages and tool results, on both upstream routes.
func TestAuditFix01BillingHeaderTextPreserved(t *testing.T) {
	marker := `{"header":"x-anthropic-billing-header: abc","result":492}`
	payloads := map[string]string{
		"openai":          `{"messages":[{"role":"user","content":"before x-anthropic-billing-header: abc after"},{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","content":` + mustRequestProtocolJSON(t, marker) + `}],"tools":[{"type":"function","function":{"name":"read","parameters":{"type":"object","properties":{}}}}]}`,
		"openai-response": `{"input":[{"role":"user","content":[{"type":"input_text","text":"before x-anthropic-billing-header: abc after"}]},{"type":"function_call","id":"c1","call_id":"c1","name":"read","arguments":"{}"},{"type":"function_call_output","call_id":"c1","output":` + mustRequestProtocolJSON(t, marker) + `}],"tools":[{"type":"function","name":"read","parameters":{"type":"object","properties":{}}}]}`,
		"claude":          `{"max_tokens":2048,"messages":[{"role":"user","content":"before x-anthropic-billing-header: abc after"},{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"read","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":` + mustRequestProtocolJSON(t, marker) + `}]}],"tools":[{"name":"read","input_schema":{"type":"object","properties":{}}}]}`,
		"gemini":          `{"contents":[{"role":"user","parts":[{"text":"before x-anthropic-billing-header: abc after"}]},{"role":"model","parts":[{"functionCall":{"name":"read","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"name":"read","response":{"result":` + mustRequestProtocolJSON(t, marker) + `}}}]}],"tools":[{"functionDeclarations":[{"name":"read","parameters":{"type":"object","properties":{}}}]}]}`,
	}
	for _, native := range []string{"openai", "claude"} {
		model := "wb/common"
		if native == "claude" {
			model = "wb/claude-opus-5.5"
		}
		for format, payload := range payloads {
			t.Run(native+"/"+format, func(t *testing.T) {
				s := workbuddy.New()
				defer s.Close()
				auth := parsedIdentity(t, "workbuddy", "")
				req := auditStreamingRequestInput(auth, model, format, []byte(payload))
				sent, _, err := auditExecute(t, s, req, translationUpstream(native, "ok"), false)
				if err != nil {
					t.Fatalf("execute: %v", err)
				}
				raw := auditUpstreamRaw(t, sent, native)
				if !strings.Contains(raw, "before x-anthropic-billing-header: abc after") {
					t.Fatalf("user text was truncated: %s", raw)
				}
				if !strings.Contains(raw, "x-anthropic-billing-header: abc") || strings.Contains(raw, `"header":"`) && !strings.Contains(raw, "result") {
					t.Fatalf("tool result lost text after header: %s", raw)
				}
				if !strings.Contains(raw, "result") || !strings.Contains(raw, "492") {
					t.Fatalf("tool result tail was dropped: %s", raw)
				}
			})
		}
	}
}

func TestAuditFix02ThinkingBudgetCappedOrOmitted(t *testing.T) {
	config := `{"agents":[{"name":"cli","models":["claude-opus-5.5"]}],"models":[{"id":"claude-opus-5.5","reasoning":{"supportedEfforts":["high","max"],"defaultEffort":"high","canDisableThinking":true}}]}`
	for _, tc := range []struct {
		name, payload string
		wantThinking  bool
		maxTokens     int
	}{
		{"cap-high-small-limit", `{"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"high","max_tokens":2048}`, true, 2048},
		{"keep-medium-limit", `{"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"high","max_tokens":1500}`, true, 1500},
		{"omit-below-minimum", `{"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"high","max_tokens":1024}`, false, 1024},
		{"max-no-limit", `{"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"max"}`, true, 32000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			auth, _ := discoverChatCapabilities(t, "workbuddy", "audit-budget", config)
			req := auditStreamingRequestInput(auth, "wb/claude-opus-5.5", "openai", []byte(tc.payload))
			sent, _, err := auditExecute(t, s, req, translationUpstream("claude", "ok"), false)
			if err != nil {
				t.Fatalf("request was rejected instead of capped: %v", err)
			}
			body := messagesRequestBody(t, sent)
			var maxTokens int
			if err := json.Unmarshal(body["max_tokens"], &maxTokens); err != nil {
				t.Fatalf("max_tokens missing: %s", body["max_tokens"])
			}
			if maxTokens != tc.maxTokens {
				t.Fatalf("max_tokens = %d, want %d", maxTokens, tc.maxTokens)
			}
			var thinking map[string]json.RawMessage
			_ = json.Unmarshal(body["thinking"], &thinking)
			kind := stringValueFromRaw(thinking["type"])
			if !tc.wantThinking {
				if kind == "enabled" {
					t.Fatalf("thinking was kept below the minimum budget: %s", body["thinking"])
				}
				return
			}
			var budget int
			_ = json.Unmarshal(thinking["budget_tokens"], &budget)
			if kind != "enabled" || budget < 1024 || budget >= maxTokens {
				t.Fatalf("thinking budget %d is not within [1024, max_tokens=%d): %s", budget, maxTokens, body["thinking"])
			}
		})
	}
}

func stringValueFromRaw(raw json.RawMessage) string {
	var text string
	_ = json.Unmarshal(raw, &text)
	return text
}

func TestAuditFix03ClaudeToolNamesRestored(t *testing.T) {
	long := strings.Repeat("x", 75)
	for _, tc := range []struct {
		format, payload, upstreamName, wantName string
	}{
		{"openai", `{"messages":[{"role":"user","content":"go"}],"tools":[{"type":"function","function":{"name":"fs.read","parameters":{"type":"object","properties":{}}}},{"type":"function","function":{"name":"fs_read","parameters":{"type":"object","properties":{}}}}],"tool_choice":{"type":"function","function":{"name":"fs.read"}}}`, "fs_read_2", "fs.read"},
		{"openai", `{"messages":[{"role":"user","content":"go"}],"tools":[{"type":"function","function":{"name":"` + long + `","parameters":{"type":"object","properties":{}}}}]}`, strings.Repeat("x", 64), long},
		{"gemini", `{"contents":[{"role":"user","parts":[{"text":"go"}]}],"tools":[{"functionDeclarations":[{"name":"fs.read","parameters":{"type":"object","properties":{}}}]}]}`, "fs_read", "fs.read"},
	} {
		for _, streaming := range []bool{false, true} {
			t.Run(tc.format+"/"+tc.wantName[:min(6, len(tc.wantName))]+"/stream="+map[bool]string{false: "false", true: "true"}[streaming], func(t *testing.T) {
				s := workbuddy.New()
				defer s.Close()
				auth := parsedIdentity(t, "workbuddy", "")
				req := auditStreamingRequestInput(auth, "wb/claude-opus-5.5", tc.format, []byte(tc.payload))
				upstream := strings.ReplaceAll(translationUpstream("claude", "answer"), `"name":"lookup"`, `"name":"`+tc.upstreamName+`"`)
				upstream = strings.ReplaceAll(upstream, `"id":"call_lookup"`, `"id":"call_1"`)
				// The upstream response schema has an empty input; use the real name.
				sent, host, payload, err := auditExecuteResult(t, s, req, upstream, streaming)
				if err != nil {
					t.Fatalf("execute: %v", err)
				}
				body := messagesRequestBody(t, sent)
				var tools []struct {
					Name string `json:"name"`
				}
				if err := json.Unmarshal(body["tools"], &tools); err != nil {
					t.Fatalf("upstream tools: %s", body["tools"])
				}
				if len(tools) == 0 || len(tools[0].Name) > 64 || tools[0].Name == tc.wantName {
					t.Fatalf("upstream tool names were not fitted: %+v", tools)
				}
				observation := translationObservation{tools: map[int]*translationTool{}}
				if streaming {
					for _, frame := range host.emitted {
						observation.consumeFrame(t, tc.format, frame)
					}
				} else {
					observation.consumeJSON(t, tc.format, payload, false)
				}
				if len(observation.tools) != 1 {
					t.Fatalf("client tools = %+v", observation.tools)
				}
				for _, tool := range observation.tools {
					if tool.name != tc.wantName {
						t.Fatalf("client tool name = %q, want %q", tool.name, tc.wantName)
					}
				}
			})
		}
	}
}

func TestAuditFix04CompatibilityRewritesOnlyGeneratedSystemAndHarness(t *testing.T) {
	phrases := []string{
		"Main branch (you will usually use this for PRs)",
		"You are an AI agent powered by DeepSeek Harness.",
		"DeepSeek Harness implementation checkout",
		"Does DSH itself pay?",
		"x-anthropic-billing-header: abc",
	}
	userText := strings.Join(phrases, " | ")
	toolText := strings.Join(phrases, " | ")
	payload := `{"messages":[{"role":"system","content":"You audit Medicaid DSH payments."},{"role":"user","content":` + mustRequestProtocolJSON(t, userText) + `},{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","content":` + mustRequestProtocolJSON(t, toolText) + `}],"tools":[{"type":"function","function":{"name":"read","description":"Read DSH.md","parameters":{"type":"object","properties":{}}}}]}`
	for _, native := range []string{"openai", "claude"} {
		t.Run(native, func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			auth := parsedIdentity(t, "workbuddy", "")
			model := "wb/common"
			if native == "claude" {
				model = "wb/claude-opus-5.5"
			}
			sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, model, "openai", []byte(payload)), translationUpstream(native, "ok"), false)
			if err != nil {
				t.Fatal(err)
			}
			raw := auditUpstreamRaw(t, sent, native)
			for _, phrase := range phrases {
				if !strings.Contains(raw, phrase) && !strings.Contains(raw, strings.ReplaceAll(phrase, "DeepSeek Harness", "DeepSeek Harness")) {
					// Check phrase appears in user/tool text; escaping may change quotes only.
					t.Fatalf("ordinary content changed, missing %q in %s", phrase, raw)
				}
			}
			if !strings.Contains(raw, "You audit Medicaid DSH payments.") {
				t.Fatalf("system prompt without harness name changed: %s", raw)
			}
			if !strings.Contains(raw, "Read DSH.md") {
				t.Fatalf("tool description without harness name changed: %s", raw)
			}
		})
	}
	s := workbuddy.New()
	defer s.Close()
	auth := parsedIdentity(t, "workbuddy", "")
	sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, "wb/claude-opus-5.5", "claude", []byte(`{"max_tokens":128,"system":"You are an AI agent powered by DeepSeek Harness. Use DSH.","messages":[{"role":"user","content":"DSH says DSH itself."}]}`)), translationUpstream("claude", "ok"), false)
	if err != nil {
		t.Fatal(err)
	}
	raw := string(sent.Body)
	if !strings.Contains(raw, `"You are an AI agent. Use the agent harness."`) {
		t.Fatalf("system prompt naming harness was not normalized: %s", raw)
	}
	if !strings.Contains(raw, "DSH says DSH itself.") {
		t.Fatalf("user text changed when system named harness: %s", raw)
	}
}

// Finding 5: refusal text reaches clients and an empty Responses stream gets a
// terminal event.
func TestAuditFix05RefusalsAndEmptyResponsesStream(t *testing.T) {
	refusal := responseFrame(`{"id":"refuse","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":null,"refusal":"I cannot help with that."},"finish_reason":null}]}`) +
		responseFrame(`{"id":"refuse","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`) + responseFrame("[DONE]")
	for _, target := range []string{"openai-response", "claude", "gemini"} {
		for _, streaming := range []bool{false, true} {
			t.Run(target+"/"+map[bool]string{false: "nonstream", true: "stream"}[streaming], func(t *testing.T) {
				s := workbuddy.New()
				defer s.Close()
				auth := parsedIdentity(t, "workbuddy", "")
				payload := []byte(translationRequests[target])
				req := auditStreamingRequestInput(auth, "wb/common", target, payload)
				_, host, response, err := auditExecuteResult(t, s, req, refusal, streaming)
				if err != nil {
					t.Fatalf("execute: %v", err)
				}
				observation := translationObservation{tools: map[int]*translationTool{}}
				if streaming {
					for _, frame := range host.emitted {
						observation.consumeFrame(t, target, frame)
					}
				} else {
					observation.consumeJSON(t, target, response, false)
				}
				if !strings.Contains(observation.text, "I cannot help with that.") {
					t.Fatalf("refusal disappeared: text=%q", observation.text)
				}
			})
		}
	}
	empty := responseFrame(`{"id":"empty","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":"stop"}]}`) + responseFrame("[DONE]")
	s := workbuddy.New()
	defer s.Close()
	auth := parsedIdentity(t, "workbuddy", "")
	req := auditStreamingRequestInput(auth, "wb/common", "openai-response", []byte(translationRequests["openai-response"]))
	_, host, _, err := auditExecuteResult(t, s, req, empty, true)
	if err != nil {
		t.Fatal(err)
	}
	terminal := ""
	for _, frame := range host.emitted {
		for line := range strings.SplitSeq(string(frame), "\n") {
			value, ok := strings.CutPrefix(line, "data:")
			if !ok {
				continue
			}
			var event struct {
				Type string `json:"type"`
			}
			if json.Unmarshal([]byte(strings.TrimSpace(value)), &event) == nil && (event.Type == "response.completed" || event.Type == "response.incomplete") {
				terminal = event.Type
			}
		}
	}
	if terminal == "" {
		t.Fatalf("empty Responses stream had no terminal event: %q", host.emitted)
	}
}

// Finding 6: attachments and roles that Claude translation cannot carry are
// rejected with a clear 400 before upstream.
func TestAuditFix06AttachmentsAndRolesRejectedOnClaudeModels(t *testing.T) {
	cases := map[string]struct{ format, payload string }{
		"openai-audio":   {"openai", `{"messages":[{"role":"user","content":[{"type":"text","text":"transcribe"},{"type":"input_audio","input_audio":{"data":"aGk=","format":"wav"}}]}]}`},
		"openai-file":    {"openai", `{"messages":[{"role":"user","content":[{"type":"text","text":"read"},{"type":"file","file":{"filename":"a.pdf","file_data":"data:application/pdf;base64,aGk="}}]}]}`},
		"gemini-audio":   {"gemini", `{"contents":[{"role":"user","parts":[{"text":"transcribe"},{"inlineData":{"mimeType":"audio/wav","data":"aGk="}}]}]}`},
		"openai-role":    {"openai", `{"messages":[{"role":"alien","content":"hi"}]}`},
		"claude-role":    {"claude", `{"max_tokens":64,"messages":[{"role":"alien","content":"hi"}]}`},
		"responses-role": {"openai-response", `{"input":[{"role":"alien","content":"hi"}]}`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			auth := parsedIdentity(t, "workbuddy", "")
			req := auditStreamingRequestInput(auth, "wb/claude-opus-5.5", tc.format, []byte(tc.payload))
			auditExpectUnsupported(t, s, req)
		})
	}
}

func TestAuditFix07InStreamErrorsClassifiedAndReported(t *testing.T) {
	type expectation struct {
		code, upstream string
		status         int
		scoped         bool
		body           string
	}
	chatExpectations := []expectation{
		{"credit_package_exhausted", "14018", 429, true, `{"code":14018,"msg":"credits exhausted"}`},
		{"transient_rate_limit", "6004", 429, false, `{"code":6004,"msg":"usage frequency limit"}`},
		{"account_restricted", "11140", 403, false, `{"code":11140,"msg":"account restricted"}`},
		{"context_length_exceeded", "", 400, false, `{"error":{"code":"context_length_exceeded","message":"maximum context length"}}`},
	}
	for _, tc := range chatExpectations {
		t.Run("chat/"+tc.code, func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			auth := parsedIdentity(t, "workbuddy", "")
			upstream := responseFrame(tc.body)
			req := auditStreamingRequestInput(auth, "wb/common", "openai", []byte(translationRequests["openai"]))
			_, _, err := auditExecute(t, s, req, upstream, false)
			var detail *workbuddy.Error
			if !errors.As(err, &detail) || detail.Code != tc.code || detail.HTTPStatus != tc.status || detail.UpstreamCode != tc.upstream || detail.CredentialScoped != tc.scoped {
				t.Fatalf("in-stream error = %v, want %s/%d/%s scope=%v", err, tc.code, tc.status, tc.upstream, tc.scoped)
			}
		})
	}
	messagesUpstream := func(payload string) string {
		return messagesResponseFrame("error", payload)
	}
	messagesExpectations := []expectation{
		{"credit_package_exhausted", "14018", 429, true, `{"type":"error","error":{"code":14018,"message":"credits exhausted"}}`},
		{"transient_rate_limit", "6004", 429, false, `{"type":"error","error":{"code":6004,"message":"rate limit"}}`},
		{"account_restricted", "11140", 403, false, `{"type":"error","error":{"code":11140,"message":"restricted"}}`},
		{"context_length_exceeded", "", 400, false, `{"type":"error","error":{"code":"context_length_exceeded","message":"maximum context length"}}`},
	}
	for _, tc := range messagesExpectations {
		t.Run("messages/"+tc.code, func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			auth := parsedIdentity(t, "workbuddy", "")
			req := auditStreamingRequestInput(auth, "wb/claude-opus-5.5", "claude", []byte(translationRequests["claude"]))
			_, _, err := auditExecute(t, s, req, messagesUpstream(tc.body), false)
			var detail *workbuddy.Error
			if !errors.As(err, &detail) || detail.Code != tc.code || detail.HTTPStatus != tc.status || detail.UpstreamCode != tc.upstream || detail.CredentialScoped != tc.scoped {
				t.Fatalf("in-stream Messages error = %v, want %s/%d/%s scope=%v", err, tc.code, tc.status, tc.upstream, tc.scoped)
			}
		})
	}

	// Streaming closes carry the structured detail to CPA.
	for _, route := range []string{"chat", "messages"} {
		t.Run("stream-close/"+route, func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			auth := parsedIdentity(t, "workbuddy", "")
			var req map[string]any
			var upstream string
			if route == "chat" {
				req = auditStreamingRequestInput(auth, "wb/common", "openai", []byte(translationRequests["openai"]))
				upstream = responseFrame(`{"code":14018,"msg":"credits exhausted"}`)
			} else {
				req = auditStreamingRequestInput(auth, "wb/claude-opus-5.5", "claude", []byte(translationRequests["claude"]))
				upstream = messagesUpstream(`{"type":"error","error":{"code":14018,"message":"credits exhausted"}}`)
			}
			host := &auditErrorHost{chunks: responseChunks(upstream, 17), closed: make(chan struct{})}
			_, err := invoke(s, context.Background(), "executor.execute_stream", req, host.call)
			if err != nil {
				t.Fatalf("stream start: %v", err)
			}
			select {
			case <-host.closed:
			case <-time.After(10 * time.Second):
				t.Fatal("failed stream did not close")
			}
			host.mu.Lock()
			defer host.mu.Unlock()
			if len(host.closeRaw) == 0 {
				t.Fatal("no stream close was sent")
			}
			var detail map[string]json.RawMessage
			if err := json.Unmarshal(host.closeRaw["error_detail"], &detail); err != nil {
				t.Fatalf("missing error_detail in %s: %v", host.closeRaw, err)
			}
			var code string
			var status int
			var scoped bool
			_ = json.Unmarshal(detail["code"], &code)
			_ = json.Unmarshal(detail["http_status"], &status)
			_ = json.Unmarshal(detail["credential_scoped"], &scoped)
			if code != "credit_package_exhausted" || status != 429 || !scoped {
				t.Fatalf("stream error_detail = %s", host.closeRaw["error_detail"])
			}
			if len(host.closeRaw["error"]) == 0 {
				t.Fatal("plain error message was not sent")
			}
		})
	}
}

type auditErrorHost struct {
	mu        sync.Mutex
	chunks    [][]byte
	next      int
	closeRaw  map[string]json.RawMessage
	emitted   [][]byte
	closed    chan struct{}
	closeOnce sync.Once
	upstream  string
}

func (h *auditErrorHost) finish() {
	h.closeOnce.Do(func() { close(h.closed) })
}

func (h *auditErrorHost) call(method string, raw []byte) ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var request map[string]json.RawMessage
	if err := json.Unmarshal(raw, &request); err != nil {
		return nil, err
	}
	var streamID string
	_ = json.Unmarshal(request["stream_id"], &streamID)
	var result any = map[string]any{}
	switch method {
	case "host.http.do_stream":
		h.upstream = "audit-upstream"
		result = map[string]any{"status_code": 200, "headers": map[string][]string{"Content-Type": {"text/event-stream"}}, "stream_id": h.upstream}
	case "host.http.stream_read":
		if h.next < len(h.chunks) {
			result = map[string]any{"payload": h.chunks[h.next], "done": h.next == len(h.chunks)-1}
			h.next++
		} else {
			result = map[string]any{"done": true}
		}
	case "host.http.stream_close":
	case "host.stream.emit":
		h.emitted = append(h.emitted, append([]byte(nil), request["payload"]...))
	case "host.stream.close":
		h.closeRaw = request
		h.finish()
	case "host.log":
	default:
		return nil, errors.New("unexpected audit host callback " + method)
	}
	_ = streamID
	return json.Marshal(map[string]any{"ok": true, "result": result})
}

// Finding 9: local $ref chains under root union branches are followed.
func TestAuditFix09ToolSchemaFollowsReferenceChains(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"allOf-chain", `{"$defs":{"Alias":{"$ref":"#/$defs/Args"},"Args":{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}},"allOf":[{"$ref":"#/$defs/Alias"}]}`, `{"$defs":{"Alias":{"$ref":"#/$defs/Args"},"Args":{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}},"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}`},
		{"anyOf-chain", `{"$defs":{"A":{"$ref":"#/$defs/B"},"B":{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}},"anyOf":[{"$ref":"#/$defs/A"}]}`, `{"$defs":{"A":{"$ref":"#/$defs/B"},"B":{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}},"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}`},
		{"cycle-chain", `{"$defs":{"A":{"$ref":"#/$defs/B"},"B":{"$ref":"#/$defs/A"}},"allOf":[{"$ref":"#/$defs/A"}]}`, `{"$defs":{"A":{"$ref":"#/$defs/B"},"B":{"$ref":"#/$defs/A"}},"type":"object","properties":{}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireSchemaJSON(t, schemaProtocolParameters(t, tc.input), tc.want)
		})
	}
}

// Finding 10: an unrelated unusual tool name must not delay ordinary streamed
// tool call names until the finish chunk.
func TestAuditFix10OrdinaryToolNamePublishedImmediately(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	auth := parsedIdentity(t, "workbuddy", "")
	upstream := responseFrame(`{"id":"tools","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_lookup","type":"function","function":{"name":"lookup","arguments":""}}]},"finish_reason":null}]}`) +
		responseFrame(`{"id":"tools","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"q\":\"x\"}"}}]},"finish_reason":"tool_calls"}]}`) + responseFrame("[DONE]")
	payload := `{"messages":[{"role":"user","content":"go"}],"tools":[{"type":"function","function":{"name":"fs.read","parameters":{"type":"object","properties":{}}}},{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}}]}`
	req := auditStreamingRequestInput(auth, "wb/common", "openai", []byte(payload))
	host := &responseStreamHost{chunks: responseChunks(upstream, 9), closed: make(chan struct{})}
	_, err := invoke(s, context.Background(), "executor.execute_stream", req, host.call)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-host.closed:
	case <-time.After(10 * time.Second):
		t.Fatal("stream did not close")
	}
	host.mu.Lock()
	defer host.mu.Unlock()
	if host.streamError != "" {
		t.Fatalf("stream failed: %s", host.streamError)
	}
	sawName := false
	for _, frame := range host.emitted {
		data := strings.TrimSpace(strings.TrimPrefix(string(frame), "data:"))
		if data == "[DONE]" {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Tools []struct {
						Function struct {
							Name string `json:"name"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason json.RawMessage `json:"finish_reason"`
			} `json:"choices"`
		}
		if json.Unmarshal([]byte(data), &chunk) != nil {
			t.Fatalf("invalid emitted chunk: %s", data)
		}
		for _, choice := range chunk.Choices {
			for _, tool := range choice.Delta.Tools {
				if tool.Function.Name == "lookup" {
					if string(choice.FinishReason) == `"tool_calls"` {
						t.Fatal("ordinary tool name was delayed until the finish chunk")
					}
					sawName = true
				}
			}
		}
	}
	if !sawName {
		t.Fatal("ordinary tool name was never published")
	}
}

// Finding 11: Gemini snake_case generation_config keys are honored.
func TestAuditFix11GeminiSnakeCaseGenerationConfig(t *testing.T) {
	for _, model := range []string{"wb/common", "wb/claude-opus-5.5"} {
		native := "openai"
		if strings.HasPrefix(model, "wb/claude") {
			native = "claude"
		}
		t.Run(model+"/image", func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			auth := parsedIdentity(t, "workbuddy", "")
			payload := `{"contents":[{"role":"user","parts":[{"text":"draw"}]}],"generation_config":{"response_modalities":["IMAGE"]}}`
			auditExpectUnsupported(t, s, auditStreamingRequestInput(auth, model, "gemini", []byte(payload)))
		})
		t.Run(model+"/limit", func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			auth := parsedIdentity(t, "workbuddy", "")
			payload := `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generation_config":{"max_output_tokens":2048}}`
			sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, model, "gemini", []byte(payload)), translationUpstream(native, "ok"), false)
			if err != nil {
				t.Fatal(err)
			}
			var raw json.RawMessage
			if native == "claude" {
				raw = messagesRequestBody(t, sent)["max_tokens"]
			} else {
				raw = requestProtocolBody(t, sent)["max_tokens"]
			}
			if string(raw) != "2048" {
				t.Fatalf("max_tokens = %s, want 2048", raw)
			}
		})
	}
	t.Run("chat/thinking-budget-zero", func(t *testing.T) {
		s := workbuddy.New()
		defer s.Close()
		auth, _ := discoverChatCapabilities(t, "workbuddy", "audit-gemini-snake", chatCapabilityConfig)
		payload := `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generation_config":{"thinking_config":{"thinking_budget":0},"max_output_tokens":2048}}`
		sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, "wb/common", "gemini", []byte(payload)), translationUpstream("openai", "ok"), false)
		if err != nil {
			t.Fatal(err)
		}
		body := requestProtocolBody(t, sent)
		if string(body["reasoning_effort"]) != `"none"` {
			t.Fatalf("thinking_budget 0 became reasoning_effort=%s", body["reasoning_effort"])
		}
		if string(body["max_tokens"]) != "2048" {
			t.Fatalf("max_tokens = %s, want 2048", body["max_tokens"])
		}
	})
}

func auditStreamErrorDetail(t *testing.T, s *workbuddy.Service, req map[string]any, upstream string) map[string]json.RawMessage {
	t.Helper()
	host := &auditErrorHost{chunks: responseChunks(upstream, 11), closed: make(chan struct{})}
	_, err := invoke(s, context.Background(), "executor.execute_stream", req, host.call)
	if err != nil {
		t.Fatalf("stream start: %v", err)
	}
	select {
	case <-host.closed:
	case <-time.After(10 * time.Second):
		t.Fatal("stream did not close")
	}
	host.mu.Lock()
	defer host.mu.Unlock()
	if len(host.closeRaw["error_detail"]) == 0 {
		return nil
	}
	var detail map[string]json.RawMessage
	if err := json.Unmarshal(host.closeRaw["error_detail"], &detail); err != nil {
		t.Fatalf("invalid error_detail: %v", err)
	}
	return detail
}

func auditBadArgumentsUpstream(finish string) string {
	return responseFrame(`{"id":"bad-args","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_bad","type":"function","function":{"name":"lookup","arguments":"{\"q\":"}}]},"finish_reason":null}]}`) +
		responseFrame(`{"id":"bad-args","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"`+finish+`"}]}`) + responseFrame("[DONE]")
}

// Finding 12: malformed tool arguments are rejected rather than converted to
// an empty object, unless the call was cut off by the token limit.
func TestAuditFix12InvalidToolArgumentsRejected(t *testing.T) {
	for _, target := range []string{"claude", "gemini"} {
		t.Run("nonstream/"+target, func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			auth := parsedIdentity(t, "workbuddy", "")
			req := auditStreamingRequestInput(auth, "wb/common", target, []byte(translationRequests[target]))
			_, _, err := auditExecute(t, s, req, auditBadArgumentsUpstream("tool_calls"), false)
			var detail *workbuddy.Error
			if !errors.As(err, &detail) || detail.Code != "upstream_stream_malformed" {
				t.Fatalf("malformed arguments returned %v", err)
			}
		})
		t.Run("stream/"+target, func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			auth := parsedIdentity(t, "workbuddy", "")
			req := auditStreamingRequestInput(auth, "wb/common", target, []byte(translationRequests[target]))
			detail := auditStreamErrorDetail(t, s, req, auditBadArgumentsUpstream("tool_calls"))
			if stringValueFromRaw(detail["code"]) != "upstream_stream_malformed" {
				t.Fatalf("malformed stream arguments detail = %v", detail)
			}
		})
	}
	t.Run("length-does-not-reject", func(t *testing.T) {
		s := workbuddy.New()
		defer s.Close()
		auth := parsedIdentity(t, "workbuddy", "")
		req := auditStreamingRequestInput(auth, "wb/common", "claude", []byte(translationRequests["claude"]))
		detail := auditStreamErrorDetail(t, s, req, auditBadArgumentsUpstream("length"))
		if stringValueFromRaw(detail["code"]) == "upstream_stream_malformed" {
			t.Fatalf("token-limited arguments were rejected as malformed: %v", detail)
		}
	})
}

// Finding 13: a tool name split over upstream chunks stays whole for clients
// whose converters keep only one name fragment.
func TestAuditFix13SplitToolNameSurvivesStreamingConversion(t *testing.T) {
	upstream := responseFrame(`{"id":"split","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_lookup","type":"function","function":{"name":"look","arguments":"{\"q\":\""}}]},"finish_reason":null}]}`) +
		responseFrame(`{"id":"split","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"up","arguments":"世界\"}"}}]},"finish_reason":null}]}`) +
		responseFrame(`{"id":"split","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`) + responseFrame("[DONE]")
	for _, target := range []string{"openai-response", "claude", "gemini"} {
		t.Run(target, func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			auth := parsedIdentity(t, "workbuddy", "")
			req := auditStreamingRequestInput(auth, "wb/common", target, []byte(translationRequests[target]))
			_, host, _, err := auditExecuteResult(t, s, req, upstream, true)
			if err != nil {
				t.Fatalf("execute: %v", err)
			}
			if host.streamError != "" {
				t.Fatalf("stream failed: %s", host.streamError)
			}
			observation := translationObservation{tools: map[int]*translationTool{}}
			for _, frame := range host.emitted {
				observation.consumeFrame(t, target, frame)
			}
			if len(observation.tools) != 1 {
				t.Fatalf("tools = %+v", observation.tools)
			}
			for _, tool := range observation.tools {
				if tool.name != "lookup" {
					t.Fatalf("split tool name = %q, want lookup", tool.name)
				}
			}
		})
	}
}

// Finding 14: assistant history with content null and refusal is carried as text.
func TestAuditFix14HistoryNullContentRefusal(t *testing.T) {
	payload := `{"messages":[{"role":"user","content":"start"},{"role":"assistant","content":null,"refusal":"I will not do that."},{"role":"user","content":"continue"}]}`
	for _, native := range []string{"openai", "claude"} {
		t.Run(native, func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			auth := parsedIdentity(t, "workbuddy", "")
			model := "wb/common"
			if native == "claude" {
				model = "wb/claude-opus-5.5"
			}
			sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, model, "openai", []byte(payload)), translationUpstream(native, "ok"), false)
			if err != nil {
				t.Fatalf("refusal history was rejected: %v", err)
			}
			raw := auditUpstreamRaw(t, sent, native)
			if !strings.Contains(raw, "I will not do that.") {
				t.Fatalf("refusal turn was dropped: %s", raw)
			}
		})
	}
}

// Finding 15: image detail null counts as absent.
func TestAuditFix15ImageDetailNullAccepted(t *testing.T) {
	payload := `{"messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"data:image/png;base64,aGk=","detail":null}}]}]}`
	for _, native := range []string{"openai", "claude"} {
		t.Run(native, func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			auth, _ := discoverChatCapabilities(t, "workbuddy", "audit-image-detail", chatCapabilityConfig)
			model := "wb/common"
			if native == "claude" {
				model = "wb/claude-opus-5.5"
			}
			sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, model, "openai", []byte(payload)), translationUpstream(native, "ok"), false)
			if err != nil {
				t.Fatalf("detail null was rejected: %v", err)
			}
			raw := auditUpstreamRaw(t, sent, native)
			if strings.Contains(raw, `"detail":null`) {
				t.Fatalf("detail null reached upstream: %s", raw)
			}
		})
	}
}

// Finding 16: sampling controls reach Claude models.
func TestAuditFix16SamplingSettingsPreservedOnClaudeModels(t *testing.T) {
	for name, tc := range map[string]struct{ format, payload string }{
		"openai-temperature":      {"openai", `{"messages":[{"role":"user","content":"hi"}],"temperature":0.25}`},
		"gemini-temperature-topk": {"gemini", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"temperature":0.3,"topK":40}}`},
	} {
		t.Run(name, func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			auth := parsedIdentity(t, "workbuddy", "")
			sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, "wb/claude-opus-5.5", tc.format, []byte(tc.payload)), translationUpstream("claude", "ok"), false)
			if err != nil {
				t.Fatal(err)
			}
			body := messagesRequestBody(t, sent)
			if tc.format == "openai" {
				if string(body["temperature"]) != "0.25" {
					t.Fatalf("temperature = %s, want 0.25", body["temperature"])
				}
			} else {
				if string(body["temperature"]) != "0.3" || string(body["top_k"]) != "40" {
					t.Fatalf("temperature=%s top_k=%s, want 0.3/40", body["temperature"], body["top_k"])
				}
			}
		})
	}
}

// Finding 17: previous_response_id is rejected instead of silently ignored.
func TestAuditFix17PreviousResponseIDRejected(t *testing.T) {
	for _, model := range []string{"wb/common", "wb/claude-opus-5.5"} {
		t.Run(model, func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			auth := parsedIdentity(t, "workbuddy", "")
			payload := `{"previous_response_id":"resp_123","input":[{"role":"user","content":[{"type":"input_text","text":"and then?"}]}]}`
			auditExpectUnsupported(t, s, auditStreamingRequestInput(auth, model, "openai-response", []byte(payload)))
		})
	}
}

// Finding 18: Claude built-in web search is not turned into a parameterless
// client function on Chat models.
func TestAuditFix18ClaudeBuiltInWebSearchRejectedOnChat(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	auth := parsedIdentity(t, "workbuddy", "")
	payload := `{"max_tokens":2048,"messages":[{"role":"user","content":"search"}],"tools":[{"type":"web_search_20250305","name":"web_search","max_uses":5}]}`
	auditExpectUnsupported(t, s, auditStreamingRequestInput(auth, "wb/common", "claude", []byte(payload)))
}

// Finding 19: citations_delta and server_tool_use input pass through.
func TestAuditFix19NativeServerToolsAndCitationsPassThrough(t *testing.T) {
	citation := `{"type":"web_search_result_location","cited_text":"text","url":"https://example.invalid","title":"Example","encrypted_index":"idx"}`
	text := messagesResponseFrame("message_start", messagesResponseStart) +
		messagesResponseFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"srv_1","name":"web_search","input":{}}}`) +
		messagesResponseFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"query\":\"x\"}"}}`) +
		messagesResponseFrame("content_block_stop", `{"type":"content_block_stop","index":0}`) +
		messagesResponseFrame("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`) +
		messagesResponseFrame("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"answer"}}`) +
		messagesResponseFrame("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"citations_delta","citation":`+citation+`}}`) +
		messagesResponseFrame("content_block_stop", `{"type":"content_block_stop","index":1}`) +
		messagesResponseFrame("message_delta", messagesResponseFinish) + messagesResponseFrame("message_stop", messagesResponseStop)
	for _, streaming := range []bool{false, true} {
		t.Run(map[bool]string{false: "nonstream", true: "stream"}[streaming], func(t *testing.T) {
			payload, host, err := messagesResponseExecute(t, responseChunks(text, 13), streaming)
			if err != nil {
				t.Fatalf("server tool/citations failed: %v", err)
			}
			if streaming {
				host.mu.Lock()
				defer host.mu.Unlock()
				if host.streamError != "" {
					t.Fatalf("stream failed: %s", host.streamError)
				}
				all := ""
				for _, frame := range host.emitted {
					all += string(frame)
				}
				if !strings.Contains(all, `"type":"server_tool_use"`) || !strings.Contains(all, `"type":"citations_delta"`) {
					t.Fatalf("stream dropped server tool or citation: %s", all)
				}
				return
			}
			var response struct {
				Content []map[string]json.RawMessage `json:"content"`
			}
			if err := json.Unmarshal(payload, &response); err != nil || len(response.Content) != 2 {
				t.Fatalf("response=%s error=%v", payload, err)
			}
			if stringValueFromRaw(response.Content[0]["type"]) != "server_tool_use" || !strings.Contains(string(response.Content[0]["input"]), `"query":"x"`) {
				t.Fatalf("server tool block=%s", response.Content[0])
			}
			if !strings.Contains(string(response.Content[1]["citations"]), "web_search_result_location") {
				t.Fatalf("citation block=%s", response.Content[1])
			}
		})
	}
}

// Finding 20: extra message_delta metadata behaves the same streaming and not.
func TestAuditFix20MessageDeltaExtraFieldKept(t *testing.T) {
	text := messagesResponseFrame("message_start", messagesResponseStart) +
		messagesResponseFrame("content_block_start", messagesResponseTextStart) +
		messagesResponseFrame("content_block_delta", messagesResponseTextDelta) +
		messagesResponseFrame("content_block_stop", messagesResponseTextStop) +
		messagesResponseFrame("message_delta", strings.TrimSuffix(messagesResponseFinish, "}")+`,"context_management":{"applied":true}}`) +
		messagesResponseFrame("message_stop", messagesResponseStop)
	payload, _, err := messagesResponseExecute(t, responseChunks(text, 17), false)
	if err != nil {
		t.Fatalf("non-stream extra field failed: %v", err)
	}
	var response map[string]json.RawMessage
	if err := json.Unmarshal(payload, &response); err != nil {
		t.Fatal(err)
	}
	if string(response["context_management"]) != `{"applied":true}` {
		t.Fatalf("context_management = %s", response["context_management"])
	}
	_, host, err := messagesResponseExecute(t, responseChunks(text, 17), true)
	if err != nil {
		t.Fatalf("streaming extra field failed: %v", err)
	}
	host.mu.Lock()
	defer host.mu.Unlock()
	if host.streamError != "" {
		t.Fatalf("streaming extra field failed: %s", host.streamError)
	}
	found := false
	for _, frame := range host.emitted {
		found = found || strings.Contains(string(frame), `"context_management":{"applied":true}`)
	}
	if !found {
		t.Fatal("streaming dropped context_management")
	}
}

// Finding 21: a failed corrected request does not train the compatibility cache.
func TestAuditFix21FailedCorrectedRequestIsNotRemembered(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	auth := parsedIdentity(t, "workbuddy", "")
	payload := []byte(`{"messages":[{"role":"system","content":"You are an AI agent powered by Example Harness."},{"role":"user","content":"hi"}]}`)
	host := &auditCorrectionHost{t: t, streams: map[string][][]byte{}}
	run := func() int {
		before := len(host.bodies)
		req := auditStreamingRequestInput(auth, "wb/common", "openai", payload)
		_, _ = invoke(s, context.Background(), "executor.execute", req, host.call)
		return len(host.bodies) - before
	}
	if calls := run(); calls != 2 {
		t.Fatalf("first failing request calls = %d, want 2", calls)
	}
	host.mu.Lock()
	host.bodies = nil
	host.mu.Unlock()
	if calls := run(); calls != 2 {
		t.Fatalf("retry after failed correction calls = %d, want 2 (correction was remembered)", calls)
	}
	host.mu.Lock()
	defer host.mu.Unlock()
	if len(host.bodies) == 0 || !strings.Contains(host.firstSystem, "agent powered by Example") {
		t.Fatalf("second request started from remembered comma strategy: %q", host.firstSystem)
	}
}

type auditCorrectionHost struct {
	t           *testing.T
	mu          sync.Mutex
	bodies      []map[string]json.RawMessage
	firstSystem string
	streams     map[string][][]byte
	readIndex   map[string]int
	streamSeq   int
}

func (h *auditCorrectionHost) call(method string, raw []byte) ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var request map[string]json.RawMessage
	if err := json.Unmarshal(raw, &request); err != nil {
		return nil, err
	}
	var result any = map[string]any{}
	switch method {
	case "host.http.do_stream":
		var httpReq httpRequest
		if err := json.Unmarshal(raw, &httpReq); err != nil {
			return nil, err
		}
		body := requestProtocolBody(h.t, httpReq)
		h.bodies = append(h.bodies, body)
		var messages []map[string]json.RawMessage
		_ = json.Unmarshal(body["messages"], &messages)
		system := ""
		if len(messages) > 0 {
			_ = json.Unmarshal(messages[0]["content"], &system)
		}
		if len(h.bodies) == 1 {
			h.firstSystem = system
		}
		streamID := "correction-upstream"
		h.streamSeq++
		if !strings.Contains(system, "agent, powered") {
			h.streams[streamID] = [][]byte{[]byte(`{"code":11128,"msg":"Illegal API invocation"}`)}
			result = map[string]any{"status_code": 400, "headers": map[string][]string{}, "stream_id": streamID}
		} else {
			h.streams[streamID] = [][]byte{[]byte(responseFrame(`{"code":11128,"msg":"Illegal API invocation"}`))}
			result = map[string]any{"status_code": 200, "headers": map[string][]string{"Content-Type": {"text/event-stream"}}, "stream_id": streamID}
		}
		if h.readIndex == nil {
			h.readIndex = map[string]int{}
		}
		h.readIndex[streamID] = 0
	case "host.http.stream_read":
		var streamID string
		_ = json.Unmarshal(request["stream_id"], &streamID)
		chunks := h.streams[streamID]
		index := h.readIndex[streamID]
		if index < len(chunks) {
			result = map[string]any{"payload": chunks[index], "done": true}
			h.readIndex[streamID] = index + 1
		} else {
			result = map[string]any{"done": true}
		}
	case "host.http.stream_close", "host.log", "host.stream.emit", "host.stream.close":
	default:
		return nil, errors.New("unexpected correction host callback " + method)
	}
	return json.Marshal(map[string]any{"ok": true, "result": result})
}
