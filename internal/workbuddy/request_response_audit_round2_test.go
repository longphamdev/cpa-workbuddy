package workbuddy_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cpa-workbuddy/internal/workbuddy"
)

func round2ClaudeBody(t *testing.T, sent httpRequest) map[string]json.RawMessage {
	t.Helper()
	var body map[string]json.RawMessage
	if err := json.Unmarshal(sent.Body, &body); err != nil {
		t.Fatalf("claude request body: %v", err)
	}
	return body
}

func round2ClaudeToolNames(t *testing.T, body map[string]json.RawMessage) []string {
	t.Helper()
	var tools []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(body["tools"], &tools); err != nil {
		t.Fatalf("claude tools = %s: %v", body["tools"], err)
	}
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, tool.Name)
	}
	return names
}

func round2AssertClaudeToolChoice(t *testing.T, body map[string]json.RawMessage, wantType, wantName string) {
	t.Helper()
	var choice struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(body["tool_choice"], &choice); err != nil {
		t.Fatalf("claude tool_choice = %s: %v", body["tool_choice"], err)
	}
	if choice.Type != wantType || choice.Name != wantName {
		t.Fatalf("claude tool_choice = %s, want type=%q name=%q", body["tool_choice"], wantType, wantName)
	}
}

func TestRequestResponseAuditRound2ChatAllowedToolsForClaude(t *testing.T) {
	long := strings.Repeat("a", 68)
	short := long[:64]
	for _, tc := range []struct {
		name, toolName, mode, wantChoice string
	}{
		{"auto", "read", "auto", "auto"},
		{"required", "read", "required", "any"},
		{"long-name-auto", long, "auto", "auto"},
		{"long-name-required", long, "required", "any"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tools := `[{"type":"function","function":{"name":"read","parameters":{"type":"object","properties":{}}}},{"type":"function","function":{"name":"write","parameters":{"type":"object","properties":{}}}}]`
			if tc.toolName == long {
				tools = `[{"type":"function","function":{"name":"read","parameters":{"type":"object","properties":{}}}},{"type":"function","function":{"name":"` + long + `","parameters":{"type":"object","properties":{}}}}]`
			}
			payload := `{"messages":[{"role":"user","content":"go"}],"tools":` + tools + `,"tool_choice":{"type":"allowed_tools","allowed_tools":{"mode":"` + tc.mode + `","tools":[{"type":"function","function":{"name":"` + tc.toolName + `"}}]}}}`
			s := workbuddy.New()
			defer s.Close()
			auth := parsedIdentity(t, "workbuddy", "")
			sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, "wb/claude-sonnet-5.5", "openai", []byte(payload)), translationUpstream("claude", "ok"), false)
			if err != nil {
				t.Fatalf("Claude allowed_tools: %v", err)
			}
			body := round2ClaudeBody(t, sent)
			wantName := tc.toolName
			if wantName == long {
				wantName = short
			}
			if got := round2ClaudeToolNames(t, body); len(got) != 1 || got[0] != wantName {
				t.Fatalf("Claude tools = %v, want only %q", got, wantName)
			}
			round2AssertClaudeToolChoice(t, body, tc.wantChoice, "")
		})
	}
	for _, mode := range []string{"auto", "required"} {
		t.Run("chat-rejects-"+mode, func(t *testing.T) {
			payload := `{"messages":[{"role":"user","content":"go"}],"tools":[{"type":"function","function":{"name":"read","parameters":{"type":"object","properties":{}}}}],"tool_choice":{"type":"allowed_tools","allowed_tools":{"mode":"` + mode + `","tools":[{"type":"function","function":{"name":"read"}}]}}}`
			s := workbuddy.New()
			defer s.Close()
			auth := parsedIdentity(t, "workbuddy", "")
			_, err := invoke(s, context.Background(), "executor.execute", auditStreamingRequestInput(auth, "wb/common", "openai", []byte(payload)), func(string, []byte) ([]byte, error) {
				t.Error("rejected Chat allowed_tools reached HTTP")
				return nil, errors.New("unexpected callback")
			})
			var detail *workbuddy.Error
			if !errors.As(err, &detail) || detail.Code != "invalid_request" || detail.HTTPStatus != 400 || detail.Message != "invalid Chat function tools or tool selection" {
				t.Fatalf("Chat allowed_tools error = %#v %v, want invalid_request 400", detail, err)
			}
		})
	}
}

func TestRequestResponseAuditRound2ResponsesClaudeSelections(t *testing.T) {
	tools := `[{"type":"function","name":"read","parameters":{"type":"object","properties":{}}},{"type":"function","name":"write","parameters":{"type":"object","properties":{}}}]`
	claudeBody := func(t *testing.T, payload string) map[string]json.RawMessage {
		t.Helper()
		s := workbuddy.New()
		defer s.Close()
		auth := parsedIdentity(t, "workbuddy", "")
		sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, "wb/claude-sonnet-5.5", "openai-response", []byte(payload)), translationUpstream("claude", "ok"), false)
		if err != nil {
			t.Fatalf("Claude request: %v", err)
		}
		return round2ClaudeBody(t, sent)
	}

	for _, selection := range []string{`"none"`, `{"type":"none"}`} {
		t.Run("none/"+selection, func(t *testing.T) {
			body := claudeBody(t, `{"input":"go","tools":`+tools+`,"tool_choice":`+selection+`}`)
			round2AssertClaudeToolChoice(t, body, "none", "")
			if got := round2ClaudeToolNames(t, body); len(got) != 2 {
				t.Fatalf("Claude none tools = %v, want declared tools retained", got)
			}
		})
	}

	t.Run("undeclared-function-rejected-both-routes", func(t *testing.T) {
		payload := `{"input":"go","tools":` + tools + `,"tool_choice":{"type":"function","name":"nope"}}`
		for _, route := range []struct{ name, model string }{{"chat", "wb/common"}, {"claude", "wb/claude-sonnet-5.5"}} {
			t.Run(route.name, func(t *testing.T) {
				s := workbuddy.New()
				defer s.Close()
				auth := parsedIdentity(t, "workbuddy", "")
				_, err := invoke(s, context.Background(), "executor.execute", auditStreamingRequestInput(auth, route.model, "openai-response", []byte(payload)), func(string, []byte) ([]byte, error) {
					t.Error("undeclared function reached HTTP")
					return nil, errors.New("unexpected callback")
				})
				var detail *workbuddy.Error
				if !errors.As(err, &detail) || detail.Code != "invalid_request" || detail.HTTPStatus != 400 || detail.Message != "invalid Chat function tools or tool selection" {
					t.Fatalf("error = %#v %v, want invalid_request 400", detail, err)
				}
			})
		}
	})

	for _, tc := range []struct {
		name, mode, wantChoice string
	}{
		{"allowed-required", "required", "any"},
		{"allowed-auto", "auto", "auto"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := claudeBody(t, `{"input":"go","tools":`+tools+`,"tool_choice":{"type":"allowed_tools","mode":"`+tc.mode+`","tools":[{"type":"function","name":"read"}]}}`)
			if got := round2ClaudeToolNames(t, body); len(got) != 1 || got[0] != "read" {
				t.Fatalf("Claude allowed tools = %v, want only read", got)
			}
			round2AssertClaudeToolChoice(t, body, tc.wantChoice, "")
		})
	}

	t.Run("allowed-tools-chat-still-rejected", func(t *testing.T) {
		payload := `{"input":"go","tools":` + tools + `,"tool_choice":{"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"read"}]}}`
		s := workbuddy.New()
		defer s.Close()
		auth := parsedIdentity(t, "workbuddy", "")
		_, err := invoke(s, context.Background(), "executor.execute", auditStreamingRequestInput(auth, "wb/common", "openai-response", []byte(payload)), func(string, []byte) ([]byte, error) {
			t.Error("rejected Chat allowed_tools reached HTTP")
			return nil, errors.New("unexpected callback")
		})
		var detail *workbuddy.Error
		if !errors.As(err, &detail) || detail.Code != "invalid_request" || detail.HTTPStatus != 400 {
			t.Fatalf("Chat Responses allowed_tools error = %#v %v, want invalid_request 400", detail, err)
		}
	})

	t.Run("allowed-tools-namespace-and-additional", func(t *testing.T) {
		nsPayload := `{"input":"go","tools":[{"type":"namespace","name":"ns","tools":[{"type":"function","name":"read","parameters":{"type":"object","properties":{}}},{"type":"function","name":"other","parameters":{"type":"object","properties":{}}}]}],"tool_choice":{"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"read","namespace":"ns"}]}}`
		body := claudeBody(t, nsPayload)
		if got := round2ClaudeToolNames(t, body); len(got) != 1 || got[0] != "ns__read" {
			t.Fatalf("Claude namespace allowed tools = %v, want only ns__read", got)
		}
		round2AssertClaudeToolChoice(t, body, "any", "")

		extraPayload := `{"input":[{"type":"additional_tools","tools":[{"type":"function","name":"extra","parameters":{"type":"object","properties":{}}}]},{"role":"user","content":"go"}],"tools":` + tools + `,"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"extra"}]}}`
		body = claudeBody(t, extraPayload)
		if got := round2ClaudeToolNames(t, body); len(got) != 1 || got[0] != "extra" {
			t.Fatalf("Claude additional_tools allowed tools = %v, want only extra", got)
		}
		round2AssertClaudeToolChoice(t, body, "auto", "")
	})

	for _, tc := range []struct {
		name, payload, wantToolChoiceName string
	}{
		{
			"namespace-function",
			`{"input":"go","tools":[{"type":"namespace","name":"ns","tools":[{"type":"function","name":"read","parameters":{"type":"object","properties":{}}}]}],"tool_choice":{"type":"function","name":"read","namespace":"ns"}}`,
			"ns__read",
		},
		{
			"additional-tools-function",
			`{"input":[{"type":"additional_tools","tools":[{"type":"function","name":"extra","parameters":{"type":"object","properties":{}}}]},{"role":"user","content":"go"}],"tools":` + tools + `,"tool_choice":{"type":"function","name":"extra"}}`,
			"extra",
		},
	} {
		t.Run(tc.name+"-still-works", func(t *testing.T) {
			body := claudeBody(t, tc.payload)
			round2AssertClaudeToolChoice(t, body, "tool", tc.wantToolChoiceName)
		})
	}

	t.Run("forced-web-search-still-works", func(t *testing.T) {
		body := claudeBody(t, `{"input":"go","tools":[{"type":"web_search"}],"tool_choice":{"type":"web_search"}}`)
		round2AssertClaudeToolChoice(t, body, "tool", "web_search")
		if !strings.Contains(string(body["tools"]), "web_search_20250305") {
			t.Fatalf("Claude web_search tools = %s", body["tools"])
		}
	})
}

func TestRequestResponseAuditRound2GeminiBlankAndSnakeMode(t *testing.T) {
	run := func(t *testing.T, native, mode string, snake bool) (string, error) {
		t.Helper()
		s := workbuddy.New()
		defer s.Close()
		auth := parsedIdentity(t, "workbuddy", "")
		model := "wb/common"
		if native == "claude" {
			model = "wb/claude-sonnet-5.5"
		}
		payload := `{"contents":[{"role":"user","parts":[{"text":"go"}]}],"tools":[{"functionDeclarations":[{"name":"read","parameters":{"type":"object","properties":{}}}]}]`
		if snake {
			payload = `{"contents":[{"role":"user","parts":[{"text":"go"}]}],"tools":[{"function_declarations":[{"name":"read","parameters":{"type":"object","properties":{}}}]}]`
		}
		config := `{"mode":` + mustRequestProtocolJSON(t, mode) + `}`
		if snake {
			payload += `,"tool_config":{"function_calling_config":` + config + `}}`
		} else {
			payload += `,"toolConfig":{"functionCallingConfig":` + config + `}}`
		}
		sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, model, "gemini", []byte(payload)), translationUpstream(native, "ok"), false)
		if err != nil {
			return "", err
		}
		return auditCanonicalBody(t, sent, native), nil
	}
	for _, native := range []string{"openai", "claude"} {
		for _, snake := range []bool{false, true} {
			name := "camel"
			if snake {
				name = "snake"
			}
			for _, mode := range []string{"", "   ", "any", "auto", "none", "ANY"} {
				t.Run(fmt.Sprintf("%s/%s/blank-or-mode-%q", native, name, mode), func(t *testing.T) {
					if mode == "" || strings.TrimSpace(mode) == "" {
						body, err := run(t, native, mode, snake)
						if err != nil {
							t.Fatalf("blank mode rejected: %v", err)
						}
						upper, err := run(t, native, "MODE_UNSPECIFIED", snake)
						if err != nil {
							t.Fatalf("free choice reference failed: %v", err)
						}
						if body != upper {
							t.Fatalf("blank mode body = %s, want free choice body %s", body, upper)
						}
						return
					}
					got, err := run(t, native, mode, snake)
					if err != nil {
						t.Fatalf("mode %q: %v", mode, err)
					}
					want, err := run(t, native, strings.ToUpper(strings.TrimSpace(mode)), false)
					if err != nil {
						t.Fatalf("canonical mode %q: %v", mode, err)
					}
					if got != want {
						t.Fatalf("mode %q body = %s, want canonical body %s", mode, got, want)
					}
				})
			}
		}
		t.Run(native+"/snake-invalid-mode", func(t *testing.T) {
			_, err := run(t, native, "bogus", true)
			var detail *workbuddy.Error
			if !errors.As(err, &detail) || detail.Code != "invalid_request" || detail.HTTPStatus != 400 || !strings.Contains(detail.Message, "toolConfig.functionCallingConfig.mode") {
				t.Fatalf("snake invalid mode error = %#v %v, want 400 naming field", detail, err)
			}
		})
	}
}

func TestRequestResponseAuditRound2CloseErrorDiagnostics(t *testing.T) {
	type cleanupLog struct {
		Stage string `json:"stage"`
		Error string `json:"error"`
	}
	decodeLog := func(t *testing.T, raw []byte) cleanupLog {
		t.Helper()
		var req struct {
			Fields map[string]string `json:"fields"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Fatalf("host.log request: %v", err)
		}
		return cleanupLog{Stage: req.Fields["stage"], Error: req.Fields["error"]}
	}

	t.Run("upstream-close-diagnostic", func(t *testing.T) {
		s := workbuddy.New()
		defer s.Close()
		auth := parsedIdentity(t, "workbuddy", "")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		reading := make(chan struct{})
		upstreamClosed := make(chan struct{})
		var upOnce sync.Once
		logged := make(chan cleanupLog, 2)
		var invokeErr error
		done := make(chan struct{})
		go func() {
			_, invokeErr = invoke(s, ctx, "executor.execute", chatWireRequest(auth, false), func(method string, raw []byte) ([]byte, error) {
				switch method {
				case "host.http.do_stream":
					return []byte(`{"ok":true,"result":{"status_code":200,"stream_id":"upstream"}}`), nil
				case "host.http.stream_read":
					close(reading)
					<-upstreamClosed
					return nil, errors.New("host cancelled pending read")
				case "host.http.stream_close":
					upOnce.Do(func() { close(upstreamClosed) })
					return nil, errors.New("upstream close failed")
				case "host.log":
					logged <- decodeLog(t, raw)
					return []byte(`{"ok":true,"result":{}}`), nil
				default:
					return nil, errors.New("unexpected callback " + method)
				}
			})
			close(done)
		}()
		<-reading
		cancel()
		<-done
		_ = invokeErr
		select {
		case entry := <-logged:
			if entry.Stage != "upstream" || entry.Error != "host callback failed" {
				t.Fatalf("cleanup log = %+v, want real host callback failure", entry)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("missing upstream cleanup log")
		}
	})

	t.Run("downstream-close-diagnostic", func(t *testing.T) {
		s := workbuddy.New()
		defer s.Close()
		auth := parsedIdentity(t, "workbuddy", "")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		reading := make(chan struct{})
		upstreamClosed := make(chan struct{})
		var upOnce sync.Once
		logged := make(chan cleanupLog, 4)
		_, err := invoke(s, ctx, "executor.execute_stream", chatWireRequest(auth, true), func(method string, raw []byte) ([]byte, error) {
			switch method {
			case "host.http.do_stream":
				return []byte(`{"ok":true,"result":{"status_code":200,"stream_id":"upstream"}}`), nil
			case "host.http.stream_read":
				close(reading)
				<-upstreamClosed
				return nil, errors.New("host cancelled pending read")
			case "host.http.stream_close":
				upOnce.Do(func() { close(upstreamClosed) })
				return []byte(`{"ok":true,"result":{}}`), nil
			case "host.stream.close":
				return nil, errors.New("downstream close failed")
			case "host.log":
				logged <- decodeLog(t, raw)
				return []byte(`{"ok":true,"result":{}}`), nil
			default:
				return nil, errors.New("unexpected callback " + method)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		<-reading
		cancel()
		select {
		case entry := <-logged:
			if entry.Stage != "downstream" || entry.Error != "host callback failed" {
				t.Fatalf("cleanup log = %+v, want real host callback failure", entry)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("missing downstream cleanup log")
		}
	})
}

func TestRequestResponseAuditRound2Non2xxAndSuccessOutcomes(t *testing.T) {
	t.Run("non-2xx-full-error-body-keeps-upstream-error-and-cooldown", func(t *testing.T) {
		usagePath := auditUsagePath(t)
		s := workbuddy.New()
		auth := parsedIdentity(t, "workbuddy", "")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		resetAt := time.Now().Add(90 * time.Minute).Truncate(time.Second).UTC()
		body := `{"code":6004,"msg":"usage exceeds frequency limit","requestId":"fixture","resetAt":` + strconv.FormatInt(resetAt.Unix(), 10) + `}`
		call := func(method string, raw []byte) ([]byte, error) {
			switch method {
			case "host.http.do_stream":
				return []byte(`{"ok":true,"result":{"status_code":400,"headers":{},"stream_id":"upstream"}}`), nil
			case "host.http.stream_read":
				return json.Marshal(map[string]any{"ok": true, "result": map[string]any{"payload": []byte(body), "done": true}})
			case "host.http.stream_close":
				cancel()
				return []byte(`{"ok":true,"result":{}}`), nil
			case "host.auth.list":
				return json.Marshal(map[string]any{"ok": true, "result": map[string]any{"files": []map[string]any{{
					"id": auth.ID, "provider": "workbuddy", "auth_index": "wb-idx-1", "name": "WorkBuddy AI · fixture", "label": "WorkBuddy AI · fixture",
					"status": "error", "status_message": "WorkBuddy usage frequency limit exceeded; usage resets at " + resetAt.Format(time.RFC3339) + " (upstream code 6004)",
					"unavailable": true,
				}}}})
			case "host.auth.get", "host.auth.get_runtime":
				return json.Marshal(map[string]any{"ok": true, "result": map[string]any{"json": json.RawMessage(auth.StorageJSON)}})
			case "host.http.do":
				return json.Marshal(map[string]any{"ok": true, "result": map[string]any{"StatusCode": 200, "Headers": map[string][]string{}, "Body": []byte(`{"code":0,"data":{"agents":[{"name":"cli","models":[]}]}}`)}})
			case "host.log":
				return []byte(`{"ok":true,"result":{}}`), nil
			default:
				return nil, errors.New("unexpected callback " + method)
			}
		}
		_, err := invoke(s, ctx, "executor.execute", chatWireRequest(auth, false), call)
		var detail *workbuddy.Error
		if !errors.As(err, &detail) || detail.Code != "transient_rate_limit" || detail.HTTPStatus != 429 {
			t.Fatalf("full error body outcome = %#v %v, want upstream 429 transient_rate_limit", detail, err)
		}
		if !strings.Contains(detail.Message, "WorkBuddy usage frequency limit exceeded") {
			t.Fatalf("full error body message = %q", detail.Message)
		}
		dashRes, dashErr := s.HandleManagement(context.Background(), "cb-dash", call, http.MethodGet, "/v0/management/plugins/cpa-workbuddy/dashboard", url.Values{}, nil, "0.2.4")
		if dashErr != nil || dashRes.StatusCode != 200 {
			t.Fatalf("dashboard failed: status=%d err=%v", dashRes.StatusCode, dashErr)
		}
		var dash workbuddy.DashboardResponse
		if err := json.Unmarshal(dashRes.Body, &dash); err != nil || len(dash.Accounts) != 1 {
			t.Fatalf("dashboard payload = %s err=%v", dashRes.Body, err)
		}
		if cooldowns := dash.Accounts[0].ModelCooldowns; len(cooldowns) != 1 || cooldowns[0].Model != "wb/common" || cooldowns[0].Reason != "6004" {
			t.Fatalf("model cooldowns = %+v, want upstream 6004 cooldown", cooldowns)
		}
		if got := auditLastUsageError(t, s, usagePath); !strings.Contains(got, "WorkBuddy usage frequency limit exceeded") || strings.Contains(got, "cancelled") {
			t.Fatalf("usage error = %q, want upstream error", got)
		}
	})

	t.Run("non-2xx-interrupted-read-cancels", func(t *testing.T) {
		s := workbuddy.New()
		defer s.Close()
		auth := parsedIdentity(t, "workbuddy", "")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		reading := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		var invokeErr error
		done := make(chan struct{})
		go func() {
			_, invokeErr = invoke(s, ctx, "executor.execute", chatWireRequest(auth, false), func(method string, _ []byte) ([]byte, error) {
				switch method {
				case "host.http.do_stream":
					return []byte(`{"ok":true,"result":{"status_code":401,"headers":{},"stream_id":"upstream"}}`), nil
				case "host.http.stream_read":
					once.Do(func() { close(reading) })
					<-release
					return nil, errors.New("host cancelled pending read")
				case "host.http.stream_close":
					return []byte(`{"ok":true,"result":{}}`), nil
				default:
					return nil, errors.New("unexpected callback " + method)
				}
			})
			close(done)
		}()
		<-reading
		cancel()
		close(release)
		<-done
		var detail *workbuddy.Error
		if !errors.As(invokeErr, &detail) || detail.Code != "request_cancelled" || detail.HTTPStatus != 408 {
			t.Fatalf("interrupted error read = %#v %v, want request_cancelled 408", detail, invokeErr)
		}
	})

	t.Run("successful-full-read-close-error-stays-host-error", func(t *testing.T) {
		usagePath := auditUsagePath(t)
		s := workbuddy.New()
		defer s.Close()
		auth := parsedIdentity(t, "workbuddy", "")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		closing := make(chan struct{})
		release := make(chan struct{})
		var invokeErr error
		done := make(chan struct{})
		go func() {
			_, invokeErr = invoke(s, ctx, "executor.execute", chatWireRequest(auth, false), func(method string, _ []byte) ([]byte, error) {
				switch method {
				case "host.http.do_stream":
					return []byte(`{"ok":true,"result":{"status_code":200,"stream_id":"upstream"}}`), nil
				case "host.http.stream_read":
					return json.Marshal(map[string]any{"ok": true, "result": map[string]any{"payload": []byte("data: {\"id\":\"a\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"), "done": true}})
				case "host.http.stream_close":
					close(closing)
					<-release
					return nil, errors.New("upstream close failed")
				case "host.log":
					return []byte(`{"ok":true,"result":{}}`), nil
				default:
					return nil, errors.New("unexpected callback " + method)
				}
			})
			close(done)
		}()
		<-closing
		cancel()
		close(release)
		<-done
		var detail *workbuddy.Error
		if !errors.As(invokeErr, &detail) || detail.Code != "host_callback_failed" || detail.HTTPStatus != 502 {
			t.Fatalf("successful full read with close error = %#v %v, want host_callback_failed 502 as base", detail, invokeErr)
		}
		if got := auditLastUsageError(t, s, usagePath); got != "host callback failed" {
			t.Fatalf("usage error = %q, want host callback failed", got)
		}
	})

	t.Run("successful-full-read-cancel-afterwards-stays-success", func(t *testing.T) {
		usagePath := auditUsagePath(t)
		s := workbuddy.New()
		auth := parsedIdentity(t, "workbuddy", "")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var closed atomic.Bool
		result, err := invoke(s, ctx, "executor.execute", chatWireRequest(auth, false), func(method string, _ []byte) ([]byte, error) {
			switch method {
			case "host.http.do_stream":
				return []byte(`{"ok":true,"result":{"status_code":200,"stream_id":"upstream"}}`), nil
			case "host.http.stream_read":
				return json.Marshal(map[string]any{"ok": true, "result": map[string]any{"payload": []byte("data: {\"id\":\"a\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"), "done": true}})
			case "host.http.stream_close":
				cancel()
				closed.Store(true)
				return []byte(`{"ok":true,"result":{}}`), nil
			case "host.log":
				return []byte(`{"ok":true,"result":{}}`), nil
			default:
				return nil, errors.New("unexpected callback " + method)
			}
		})
		if err != nil {
			t.Fatalf("full successful read failed after cancellation: %v", err)
		}
		if !closed.Load() {
			t.Fatal("stream close was not called")
		}
		if _, ok := result.(workbuddy.ExecutorResponse); !ok {
			t.Fatalf("result type = %T, want ExecutorResponse", result)
		}
		if got := auditLastUsageError(t, s, usagePath); got != "" {
			t.Fatalf("usage error = %q, want success", got)
		}
	})
}
