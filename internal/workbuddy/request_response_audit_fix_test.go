package workbuddy_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"cpa-workbuddy/internal/workbuddy"
)

func auditTitle(lower string) string {
	if lower == "" {
		return ""
	}
	return strings.ToUpper(lower[:1]) + lower[1:]
}

func auditUsagePath(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "usage.json")
	t.Setenv(workbuddy.UsagePathEnv, path)
	return path
}

func auditLastUsageError(t *testing.T, s *workbuddy.Service, path string) string {
	t.Helper()
	s.Close()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read usage file: %v", err)
	}
	var doc struct {
		Events []struct {
			Error string `json:"e"`
		} `json:"events"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode usage file: %v", err)
	}
	if len(doc.Events) == 0 {
		t.Fatalf("no usage events recorded: %s", raw)
	}
	return doc.Events[0].Error
}

func auditAssertCancellationError(t *testing.T, err error) {
	t.Helper()
	var detail *workbuddy.Error
	if !errors.As(err, &detail) || detail.Code != "request_cancelled" || detail.HTTPStatus != 408 || detail.Message != "WorkBuddy request was cancelled or expired" {
		t.Fatalf("error = %#v %v, want request_cancelled 408", detail, err)
	}
}

func TestRequestResponseAuditCancellationOverridesHostCallbackErrors(t *testing.T) {
	const cancelled = "WorkBuddy request was cancelled or expired"

	t.Run("stream-read/nonstream", func(t *testing.T) {
		usagePath := auditUsagePath(t)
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
					return []byte(`{"ok":true,"result":{"status_code":200,"stream_id":"upstream"}}`), nil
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
		auditAssertCancellationError(t, invokeErr)
		if got := auditLastUsageError(t, s, usagePath); got != cancelled {
			t.Fatalf("usage error = %q, want %q", got, cancelled)
		}
	})

	t.Run("stream-read/nonstream/uncancelled-host-error", func(t *testing.T) {
		usagePath := auditUsagePath(t)
		s := workbuddy.New()
		defer s.Close()
		auth := parsedIdentity(t, "workbuddy", "")
		_, err := invoke(s, context.Background(), "executor.execute", chatWireRequest(auth, false), func(method string, _ []byte) ([]byte, error) {
			switch method {
			case "host.http.do_stream":
				return []byte(`{"ok":true,"result":{"status_code":200,"stream_id":"upstream"}}`), nil
			case "host.http.stream_read":
				return nil, errors.New("host transport failed")
			case "host.http.stream_close":
				return []byte(`{"ok":true,"result":{}}`), nil
			default:
				return nil, errors.New("unexpected callback " + method)
			}
		})
		var detail *workbuddy.Error
		if !errors.As(err, &detail) || detail.Code != "host_callback_failed" || detail.HTTPStatus != 502 {
			t.Fatalf("uncancelled host error = %#v %v, want host_callback_failed 502", detail, err)
		}
		if got := auditLastUsageError(t, s, usagePath); got != "host callback failed" {
			t.Fatalf("usage error = %q, want host callback failed", got)
		}
	})

	t.Run("do-stream", func(t *testing.T) {
		usagePath := auditUsagePath(t)
		s := workbuddy.New()
		defer s.Close()
		auth := parsedIdentity(t, "workbuddy", "")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		entered := make(chan struct{})
		release := make(chan struct{})
		var invokeErr error
		done := make(chan struct{})
		go func() {
			_, invokeErr = invoke(s, ctx, "executor.execute", chatWireRequest(auth, false), func(method string, _ []byte) ([]byte, error) {
				if method != "host.http.do_stream" {
					return nil, errors.New("unexpected callback " + method)
				}
				close(entered)
				<-release
				return nil, errors.New("host cancelled pending open")
			})
			close(done)
		}()
		<-entered
		cancel()
		close(release)
		<-done
		auditAssertCancellationError(t, invokeErr)
		if got := auditLastUsageError(t, s, usagePath); got != cancelled {
			t.Fatalf("usage error = %q, want %q", got, cancelled)
		}
	})

	t.Run("stream-close", func(t *testing.T) {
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
					return nil, errors.New("host cancelled pending close")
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
			t.Fatalf("close error = %#v %v, want host_callback_failed 502", detail, invokeErr)
		}
		if got := auditLastUsageError(t, s, usagePath); got != "host callback failed" {
			t.Fatalf("usage error = %q, want host callback failed", got)
		}
	})

	t.Run("stream-read/streaming", func(t *testing.T) {
		usagePath := auditUsagePath(t)
		s := workbuddy.New()
		auth := parsedIdentity(t, "workbuddy", "")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		reading := make(chan struct{})
		upstreamClosed := make(chan struct{})
		allowUpstreamClose := make(chan struct{})
		downstreamClosed := make(chan struct{})
		var upOnce, downOnce sync.Once
		_, err := invoke(s, ctx, "executor.execute_stream", chatWireRequest(auth, true), func(method string, _ []byte) ([]byte, error) {
			switch method {
			case "host.http.do_stream":
				return []byte(`{"ok":true,"result":{"status_code":200,"stream_id":"upstream"}}`), nil
			case "host.http.stream_read":
				close(reading)
				<-upstreamClosed
				return nil, errors.New("host cancelled pending read")
			case "host.http.stream_close":
				upOnce.Do(func() { close(upstreamClosed) })
				<-allowUpstreamClose
				return []byte(`{"ok":true,"result":{}}`), nil
			case "host.stream.close":
				downOnce.Do(func() { close(downstreamClosed) })
				return []byte(`{"ok":true,"result":{}}`), nil
			case "host.log":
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
		case <-downstreamClosed:
		case <-time.After(3 * time.Second):
			t.Fatal("downstream did not close")
		}
		close(allowUpstreamClose)
		if got := auditLastUsageError(t, s, usagePath); got != cancelled {
			t.Fatalf("usage error = %q, want %q", got, cancelled)
		}
	})

	t.Run("stream-emit/streaming", func(t *testing.T) {
		usagePath := auditUsagePath(t)
		s := workbuddy.New()
		auth := parsedIdentity(t, "workbuddy", "")
		ctx, cancel := context.WithCancel(context.Background())
		emitting := make(chan struct{})
		downstreamClosed := make(chan struct{})
		var downOnce sync.Once
		_, err := invoke(s, ctx, "executor.execute_stream", chatWireRequest(auth, true), func(method string, _ []byte) ([]byte, error) {
			switch method {
			case "host.http.do_stream":
				return []byte(`{"ok":true,"result":{"status_code":200,"stream_id":"upstream"}}`), nil
			case "host.http.stream_read":
				return json.Marshal(map[string]any{"ok": true, "result": map[string]any{"payload": []byte("data: {\"id\":\"a\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"), "done": true}})
			case "host.stream.emit":
				close(emitting)
				<-downstreamClosed
				return nil, errors.New("host cancelled blocked emission")
			case "host.stream.close":
				downOnce.Do(func() { close(downstreamClosed) })
				return []byte(`{"ok":true,"result":{}}`), nil
			case "host.http.stream_close":
				return []byte(`{"ok":true,"result":{}}`), nil
			default:
				return nil, errors.New("unexpected callback " + method)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		<-emitting
		cancel()
		if got := auditLastUsageError(t, s, usagePath); got != cancelled {
			t.Fatalf("usage error = %q, want %q", got, cancelled)
		}
	})
}

func auditBody(t *testing.T, sent httpRequest, native string) map[string]json.RawMessage {
	t.Helper()
	if native == "claude" {
		return messagesRequestBody(t, sent)
	}
	return requestProtocolBody(t, sent)
}

func auditCanonicalBody(t *testing.T, sent httpRequest, native string) string {
	t.Helper()
	raw, err := json.Marshal(auditBody(t, sent, native))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func auditToolChoice(t *testing.T, sent httpRequest, native string) any {
	t.Helper()
	raw := auditBody(t, sent, native)["tool_choice"]
	if len(raw) == 0 {
		return nil
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("tool_choice = %s: %v", raw, err)
	}
	return value
}

func TestRequestResponseAuditGeminiCallingModeCases(t *testing.T) {
	for _, route := range []struct {
		name, model, native string
	}{{"chat", "wb/common", "openai"}, {"claude", "wb/claude-sonnet-5.5", "claude"}} {
		run := func(t *testing.T, mode, allowed string) (httpRequest, error) {
			t.Helper()
			s := workbuddy.New()
			defer s.Close()
			auth := parsedIdentity(t, "workbuddy", "")
			config := `"mode":` + mustRequestProtocolJSON(t, mode)
			if allowed != "" {
				config += `,"allowedFunctionNames":` + allowed
			}
			payload := `{"contents":[{"role":"user","parts":[{"text":"go"}]}],"tools":[{"functionDeclarations":[{"name":"read","parameters":{"type":"object","properties":{}}},{"name":"write","parameters":{"type":"object","properties":{}}}]}],"toolConfig":{"functionCallingConfig":{` + config + `}}}`
			sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, route.model, "gemini", []byte(payload)), translationUpstream(route.native, "ok"), false)
			return sent, err
		}
		for _, tc := range []struct{ mode, allowed string }{
			{"ANY", ""},
			{"ANY", `["read"]`},
			{"AUTO", ""},
			{"NONE", ""},
			{"NONE", `["read"]`},
		} {
			t.Run(route.name+"/"+tc.mode+"/"+tc.allowed, func(t *testing.T) {
				upper, err := run(t, tc.mode, tc.allowed)
				if err != nil {
					t.Fatalf("uppercase %s: %v", tc.mode, err)
				}
				wantBody := auditCanonicalBody(t, upper, route.native)
				choice := auditToolChoice(t, upper, route.native)
				switch tc.mode {
				case "ANY":
					if tc.allowed == "" {
						if route.native == "openai" && choice != "required" || route.native == "claude" && fmt.Sprint(choice) != "map[type:any]" {
							t.Fatalf("ANY choice = %#v", choice)
						}
					} else if route.native == "openai" {
						if choice != "read" {
							t.Fatalf("ANY allowed choice = %#v", choice)
						}
					} else if fmt.Sprint(choice) != "map[name:read type:tool]" {
						t.Fatalf("ANY allowed choice = %#v", choice)
					}
				case "AUTO":
					if route.native == "openai" && choice != "auto" || route.native == "claude" && fmt.Sprint(choice) != "map[type:auto]" {
						t.Fatalf("AUTO choice = %#v", choice)
					}
				case "NONE":
					if route.native == "openai" {
						if choice != nil || auditBody(t, upper, "openai")["tools"] != nil {
							t.Fatalf("NONE chat choice=%#v tools=%s", choice, auditBody(t, upper, "openai")["tools"])
						}
					} else if fmt.Sprint(choice) != "map[type:none]" {
						t.Fatalf("NONE claude choice = %#v", choice)
					}
				}
				for _, spelling := range []string{strings.ToLower(tc.mode), auditTitle(strings.ToLower(tc.mode)), " " + strings.ToLower(tc.mode) + " "} {
					sent, err := run(t, spelling, tc.allowed)
					if err != nil {
						t.Fatalf("spelling %q: %v", spelling, err)
					}
					if got := auditCanonicalBody(t, sent, route.native); got != wantBody {
						t.Fatalf("spelling %q body = %s, want %s", spelling, got, wantBody)
					}
				}
			})
		}
		for _, mode := range []string{"VALIDATED", "MODE_UNSPECIFIED"} {
			for _, spelling := range []string{mode, strings.ToLower(mode), auditTitle(strings.ToLower(mode))} {
				t.Run(route.name+"/"+spelling, func(t *testing.T) {
					sent, err := run(t, spelling, "")
					if err != nil {
						t.Fatalf("defined mode %q rejected: %v", spelling, err)
					}
					if choice := auditToolChoice(t, sent, route.native); choice != nil {
						t.Fatalf("mode %q forced choice %#v, want free choice", spelling, choice)
					}
					if len(auditBody(t, sent, route.native)["tools"]) == 0 {
						t.Fatalf("mode %q dropped tool declarations", spelling)
					}
				})
			}
		}
		for _, mode := range []string{"SOMETIMES", "REQUIRED"} {
			t.Run(route.name+"/invalid/"+mode, func(t *testing.T) {
				_, err := run(t, mode, "")
				var detail *workbuddy.Error
				if !errors.As(err, &detail) || detail.Code != "invalid_request" || detail.HTTPStatus != 400 || !strings.Contains(detail.Message, "toolConfig.functionCallingConfig.mode") {
					t.Fatalf("mode %q error = %#v %v, want 400 naming field", mode, detail, err)
				}
			})
		}
	}
}

func auditAssertToolChoice(t *testing.T, sent httpRequest, native, want string) {
	t.Helper()
	switch native {
	case "openai":
		choice := auditBody(t, sent, "openai")["tool_choice"]
		if string(choice) != mustRequestProtocolJSON(t, want) {
			t.Fatalf("chat tool_choice = %s, want %q", choice, want)
		}
	case "claude":
		raw := auditBody(t, sent, "claude")["tool_choice"]
		var got struct {
			Type string `json:"type"`
			Name string `json:"name"`
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("claude tool_choice = %s: %v", raw, err)
		}
		switch want {
		case "required":
			if got.Type != "any" {
				t.Fatalf("claude tool_choice = %s, want any", raw)
			}
		case "auto", "none":
			if got.Type != want {
				t.Fatalf("claude tool_choice = %s, want %s", raw, want)
			}
		default:
			if got.Type != "tool" || got.Name != want {
				t.Fatalf("claude tool_choice = %s, want tool %q", raw, want)
			}
		}
	}
}

func TestRequestResponseAuditOpenAIToolChoiceCase(t *testing.T) {
	for _, format := range []string{"openai", "openai-response"} {
		tools := `[{"type":"function","function":{"name":"read","parameters":{"type":"object","properties":{}}}},{"type":"function","function":{"name":"write","parameters":{"type":"object","properties":{}}}}]`
		if format == "openai-response" {
			tools = `[{"type":"function","name":"read","parameters":{"type":"object","properties":{}}},{"type":"function","name":"write","parameters":{"type":"object","properties":{}}}]`
		}
		payload := func(choice string) []byte {
			if format == "openai" {
				return []byte(`{"messages":[{"role":"user","content":"go"}],"tools":` + tools + `,"tool_choice":` + choice + `}`)
			}
			return []byte(`{"input":"go","tools":` + tools + `,"tool_choice":` + choice + `}`)
		}
		choices := []struct{ name, choice, want string }{
			{"object-function-upper", map[bool]string{true: `{"type":"FUNCTION","function":{"name":"read"}}`, false: `{"type":"FUNCTION","name":"read"}`}[format == "openai"], "read"},
			{"object-required-lower", `{"type":"required"}`, "required"},
			{"object-required-upper", `{"type":"REQUIRED"}`, "required"},
			{"object-auto-lower", `{"type":"auto"}`, "auto"},
			{"object-auto-upper", `{"type":"AUTO"}`, "auto"},
			{"string-tool-name", `"read"`, "read"},
		}
		for _, tc := range choices {
			for _, route := range []struct{ name, model, native string }{{"chat", "wb/common", "openai"}, {"claude", "wb/claude-sonnet-5.5", "claude"}} {
				t.Run(format+"/"+tc.name+"/"+route.name, func(t *testing.T) {
					s := workbuddy.New()
					defer s.Close()
					auth := parsedIdentity(t, "workbuddy", "")
					sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, route.model, format, payload(tc.choice)), translationUpstream(route.native, "ok"), false)
					if err != nil {
						t.Fatalf("execute: %v", err)
					}
					auditAssertToolChoice(t, sent, route.native, tc.want)
				})
			}
		}
		for _, route := range []struct{ name, model, native string }{{"chat", "wb/common", "openai"}, {"claude", "wb/claude-sonnet-5.5", "claude"}} {
			t.Run(format+"/object-none-upper/"+route.name, func(t *testing.T) {
				run := func(choice string) string {
					t.Helper()
					s := workbuddy.New()
					defer s.Close()
					auth := parsedIdentity(t, "workbuddy", "")
					sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, route.model, format, payload(choice)), translationUpstream(route.native, "ok"), false)
					if err != nil {
						t.Fatalf("execute %s: %v", choice, err)
					}
					return auditCanonicalBody(t, sent, route.native)
				}
				lower := run(`{"type":"none"}`)
				upper := run(`{"type":"NONE"}`)
				if upper != lower {
					t.Fatalf("upper body = %s, want lowercase body %s", upper, lower)
				}
				if route.native == "openai" {
					var body map[string]json.RawMessage
					if err := json.Unmarshal([]byte(upper), &body); err != nil {
						t.Fatal(err)
					}
					if body["tool_choice"] != nil || body["tools"] != nil {
						t.Fatalf("chat none body = %s, want no tools or choice", upper)
					}
				}
			})
		}
		for _, route := range []struct{ name, model, native string }{{"chat", "wb/common", "openai"}, {"claude", "wb/claude-sonnet-5.5", "claude"}} {
			t.Run(format+"/string-REQUIRED/"+route.name, func(t *testing.T) {
				s := workbuddy.New()
				defer s.Close()
				auth := parsedIdentity(t, "workbuddy", "")
				_, err := invoke(s, context.Background(), "executor.execute", auditStreamingRequestInput(auth, route.model, format, payload(`"REQUIRED"`)), func(string, []byte) ([]byte, error) {
					t.Error("rejected selection reached HTTP")
					return nil, errors.New("unexpected callback")
				})
				var detail *workbuddy.Error
				if !errors.As(err, &detail) || detail.Code != "invalid_request" || detail.HTTPStatus != 400 || detail.Message != "invalid Chat function tools or tool selection" {
					t.Fatalf("error = %#v %v, want invalid_request 400", detail, err)
				}
			})
		}
	}
}
