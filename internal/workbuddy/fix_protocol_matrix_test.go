package workbuddy_test

import (
	"strings"
	"testing"

	"cpa-workbuddy/internal/workbuddy"
)

// TestFixProtocolClientShapes exercises realistic current-client shapes from
// each supported protocol on both WorkBuddy routes (Chat-native and
// Claude-native).
func TestFixProtocolClientShapes(t *testing.T) {
	shapes := []struct {
		name   string
		format string
		body   string
	}{
		{
			name:   "openai-pi",
			format: "openai",
			body: `{
				"stream":true,
				"messages":[
					{"role":"system","content":"You are Pi, a coding agent."},
					{"role":"user","content":[{"type":"text","text":"look at this"},{"type":"image_url","image_url":{"url":"data:image/png;base64,aGk=","detail":null}}]},
					{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"read","arguments":"{\"path\":\"a\"}"}}]},
					{"role":"tool","tool_call_id":"call_1","content":[{"type":"text","text":"file body"}]},
					{"role":"assistant","content":"done"},
					{"role":"user","content":"next"}
				],
				"tools":[{"type":"function","function":{"name":"read","description":"Read file","parameters":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]},"strict":true}}],
				"tool_choice":"auto",
				"parallel_tool_calls":true,
				"reasoning_effort":"high",
				"max_completion_tokens":1024,
				"temperature":0.5,
				"top_p":0.9,
				"presence_penalty":0,
				"stream_options":{"include_usage":true}
			}`,
		},
		{
			name:   "openai-tool-image-output",
			format: "openai",
			body: `{
				"messages":[
					{"role":"user","content":"screenshot"},
					{"role":"assistant","content":null,"tool_calls":[{"id":"call_img","type":"function","function":{"name":"capture","arguments":"{}"}}]},
					{"role":"tool","tool_call_id":"call_img","content":[{"type":"text","text":"captured"},{"type":"image_url","image_url":{"url":"data:image/png;base64,aGk=","detail":"low"}}]},
					{"role":"user","content":"describe"}
				],
				"tools":[{"type":"function","function":{"name":"capture","parameters":{"type":"object","properties":{}}}}]
			}`,
		},
		{
			name:   "responses-codex",
			format: "openai-response",
			body: `{
				"instructions":"You are Codex.",
				"input":[
					{"type":"message","role":"developer","content":[{"type":"input_text","text":"Sandbox rules"}]},
					{"type":"message","role":"user","content":[{"type":"input_text","text":"inspect file"},{"type":"input_image","image_url":"data:image/png;base64,aGk=","detail":"original"}]},
					{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"thinking"}],"content":null,"encrypted_content":"abc"},
					{"type":"function_call","id":"fc_1","call_id":"call_1","name":"exec_command","arguments":"{\"cmd\":\"ls\"}","status":"completed"},
					{"type":"function_call_output","call_id":"call_1","output":"file.txt\n","status":"completed"},
					{"type":"custom_tool_call","id":"ctc_1","call_id":"call_2","name":"apply_patch","input":"*** Begin Patch","status":"completed"},
					{"type":"custom_tool_call_output","call_id":"call_2","output":"Done","status":"completed"},
					{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Here is result.","annotations":[]}],"status":"completed"},
					{"type":"message","role":"user","content":[{"type":"input_text","text":"thanks"}]}
				],
				"tools":[
					{"type":"function","name":"exec_command","description":"Run command","strict":false,"parameters":{"type":"object","properties":{"cmd":{"type":"string"}},"required":["cmd"],"additionalProperties":false}},
					{"type":"custom","name":"apply_patch","description":"Apply patch","format":{"type":"grammar","syntax":"lark","definition":"start: patch"}},
					{"type":"web_search","external_web_access":true}
				],
				"tool_choice":"auto",
				"parallel_tool_calls":true,
				"reasoning":{"effort":"high","summary":"auto"},
				"include":["reasoning.encrypted_content"],
				"store":false,
				"stream":true,
				"prompt_cache_key":"abc",
				"safety_identifier":"user",
				"text":{"verbosity":"medium"},
				"client_metadata":{"x":"y"}
			}`,
		},
		{
			name:   "responses-tool-output-images",
			format: "openai-response",
			body: `{
				"input":[
					{"role":"user","content":[{"type":"input_text","text":"screenshot"}]},
					{"type":"function_call","call_id":"call_img","name":"capture","arguments":"{}"},
					{"type":"function_call_output","call_id":"call_img","output":[{"type":"input_text","text":"captured"},{"type":"input_image","image_url":"data:image/png;base64,aGk=","detail":"low"}]},
					{"role":"user","content":[{"type":"input_text","text":"describe"}]}
				],
				"tools":[{"type":"function","name":"capture","parameters":{"type":"object","properties":{}}}]
			}`,
		},
		{
			name:   "responses-lite-additional-tools",
			format: "openai-response",
			body: `{
				"input":[
					{"type":"message","role":"user","content":[{"type":"input_text","text":"list"}]},
					{"type":"additional_tools","tools":[{"type":"function","name":"list_dir","parameters":{"type":"object","properties":{}}}]},
					{"type":"function_call","call_id":"call_ls","name":"list_dir","arguments":"{}"},
					{"type":"function_call_output","call_id":"call_ls","output":"README.md"},
					{"type":"message","role":"user","content":[{"type":"input_text","text":"read it"}]}
				]
			}`,
		},
		{
			name:   "responses-null-arguments",
			format: "openai-response",
			body: `{
				"input":[
					{"role":"user","content":[{"type":"input_text","text":"run"}]},
					{"type":"function_call","call_id":"call_null","name":"no_args","arguments":null},
					{"type":"function_call_output","call_id":"call_null","output":"ok"},
					{"type":"function_call","call_id":"call_empty","name":"no_args","arguments":""},
					{"type":"function_call_output","call_id":"call_empty","output":"ok2"},
					{"role":"user","content":[{"type":"input_text","text":"done"}]}
				],
				"tools":[{"type":"function","name":"no_args","parameters":{"type":"object","properties":{}}}]
			}`,
		},
		{
			name:   "claude-code",
			format: "claude",
			body: `{
				"max_tokens":32000,
				"stream":true,
				"system":[
					{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude.","cache_control":{"type":"ephemeral"}},
					{"type":"text","text":"Environment: linux","cache_control":{"type":"ephemeral"}}
				],
				"messages":[
					{"role":"user","content":[{"type":"text","text":"inspect"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGk="}}]},
					{"role":"assistant","content":[
						{"type":"thinking","thinking":"We need to read.","signature":"sig-abc"},
						{"type":"text","text":"I'll read it."},
						{"type":"tool_use","id":"toolu_1","name":"Read","input":{"file_path":"/tmp/a"}}
					]},
					{"role":"user","content":[
						{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"file body"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGk="}}],"is_error":false},
						{"type":"text","text":"now summarize"}
					]}
				],
				"tools":[
					{"name":"Read","description":"Read a file","input_schema":{"type":"object","properties":{"file_path":{"type":"string"}},"required":["file_path"]},"cache_control":{"type":"ephemeral"}},
					{"name":"Edit","description":"Edit a file","input_schema":{"type":"object","properties":{"file_path":{"type":"string"},"old_string":{"type":"string"},"new_string":{"type":"string"}},"required":["file_path","old_string","new_string"]}}
				],
				"tool_choice":{"type":"auto","disable_parallel_tool_use":false},
				"thinking":{"type":"enabled","budget_tokens":16000},
				"metadata":{"user_id":"user_abc_account__session_123"},
				"temperature":1,
				"top_p":0.95,
				"context_management":{"edits":[{"type":"clear_tool_uses_20250919"}]}
			}`,
		},
		{
			name:   "claude-redacted-and-url-image",
			format: "claude",
			body: `{
				"max_tokens":4096,
				"messages":[
					{"role":"user","content":[{"type":"text","text":"look"},{"type":"image","source":{"type":"url","url":"https://example.com/a.png"}}]},
					{"role":"assistant","content":[{"type":"redacted_thinking","data":"opaque"},{"type":"text","text":"seen"}]},
					{"role":"user","content":"next"}
				]
			}`,
		},
		{
			name:   "gemini-cli",
			format: "gemini",
			body: `{
				"contents":[
					{"role":"user","parts":[{"text":"inspect file"}]},
					{"role":"model","parts":[
						{"thought":true,"text":"thinking","thoughtSignature":"sig"},
						{"functionCall":{"name":"read_file","args":{"path":"a"},"id":"call_1"}}
					]},
					{"role":"user","parts":[
						{"functionResponse":{"name":"read_file","id":"call_1","response":{"output":"file body","error":null}}}
					]},
					{"role":"model","parts":[{"text":"summary"}]},
					{"role":"user","parts":[{"text":"thanks"},{"inlineData":{"mimeType":"image/png","data":"aGk="}}]}
				],
				"systemInstruction":{"parts":[{"text":"You are Gemini CLI."}],"role":"user"},
				"tools":[
					{"functionDeclarations":[{"name":"read_file","description":"Read file","parameters":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}}]},
					{"googleSearch":{}}
				],
				"toolConfig":{"functionCallingConfig":{"mode":"AUTO","allowedFunctionNames":["read_file"]}},
				"generationConfig":{"temperature":0.2,"topP":0.95,"topK":40,"maxOutputTokens":2048,"thinkingConfig":{"includeThoughts":true,"thinkingBudget":1024}},
				"safetySettings":[{"category":"HARM_CATEGORY_HARASSMENT","threshold":"BLOCK_NONE"}]
			}`,
		},
		{
			name:   "gemini-snake-case",
			format: "gemini",
			body: `{
				"contents":[{"role":"user","parts":[{"text":"read"},{"inline_data":{"mime_type":"image/png","data":"aGk="}}]}],
				"system_instruction":{"parts":[{"text":"System"}]},
				"tools":[{"function_declarations":[{"name":"read_file","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}]}],
				"tool_config":{"function_calling_config":{"mode":"AUTO"}},
				"generation_config":{"max_output_tokens":1024,"thinking_config":{"thinking_budget":1024}}
			}`,
		},
	}
	for _, shape := range shapes {
		for _, route := range []struct{ model, native string }{{"wb/common", "openai"}, {"wb/claude-opus-5.5", "claude"}} {
			t.Run(shape.name+"/"+route.native, func(t *testing.T) {
				s := workbuddy.New()
				defer s.Close()
				auth, _ := discoverChatCapabilities(t, "workbuddy", "fix-shapes", chatCapabilityConfig)
				sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, route.model, shape.format, []byte(shape.body)), translationUpstream(route.native, "ok"), false)
				if err != nil {
					t.Fatalf("client shape rejected on %s: %v", route.native, err)
				}
				raw := auditUpstreamRaw(t, sent, route.native)
				if !strings.Contains(raw, "messages") && !strings.Contains(raw, "contents") {
					t.Fatalf("upstream body missing conversation: %s", raw)
				}
			})
		}
	}
}

func TestFixProtocolReviewValidShapes(t *testing.T) {
	valid := []struct {
		name   string
		format string
		body   string
	}{
		{
			name:   "responses-input-file-data-claude-only",
			format: "openai-response",
			body:   `{"input":[{"role":"user","content":[{"type":"input_text","text":"read"},{"type":"input_file","filename":"a.pdf","file_data":"data:application/pdf;base64,aGk="}]}]}`,
		},
		{
			name:   "responses-remote-image",
			format: "openai-response",
			body:   `{"input":[{"role":"user","content":[{"type":"input_text","text":"look"},{"type":"input_image","image_url":"https://example.com/a.png","detail":"high"}]}]}`,
		},
		{
			name:   "openai-null-optionals",
			format: "openai",
			body: `{
				"messages":[
					{"role":"system","content":"System"},
					{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"data:image/png;base64,aGk=","detail":null}}]},
					{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"read","arguments":"{}"}}]},
					{"role":"tool","tool_call_id":"call_1","content":"ok"},
					{"role":"user","content":"done"}
				],
				"tools":[{"type":"function","function":{"name":"read","description":null,"parameters":{"type":"object","properties":{}},"strict":null}}],
				"tool_choice":null,
				"parallel_tool_calls":null,
				"reasoning_effort":null,
				"max_completion_tokens":null,
				"temperature":null,
				"top_p":null,
				"stream_options":null
			}`,
		},
		{
			name:   "responses-null-optionals",
			format: "openai-response",
			body: `{
				"instructions":null,
				"input":[
					{"type":"message","role":"developer","content":"Dev"},
					{"type":"message","role":"user","content":[{"type":"input_text","text":"look"},{"type":"input_image","image_url":"data:image/png;base64,aGk=","detail":null}]},
					{"type":"reasoning","summary":null,"content":null,"encrypted_content":null},
					{"type":"function_call","call_id":"call_1","name":"read","arguments":"{}","status":null},
					{"type":"function_call_output","call_id":"call_1","output":"ok","status":null},
					{"type":"message","role":"user","content":"done"}
				],
				"tools":[{"type":"function","name":"read","description":null,"parameters":{"type":"object","properties":{}},"strict":null}],
				"tool_choice":null,
				"parallel_tool_calls":null,
				"reasoning":{"effort":"high","summary":null},
				"include":null,
				"store":false,
				"text":null
			}`,
		},
		{
			name:   "claude-null-optionals",
			format: "claude",
			body: `{
				"max_tokens":2048,
				"system":null,
				"messages":[
					{"role":"user","content":[{"type":"text","text":"look"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGk="}}]},
					{"role":"assistant","content":[{"type":"text","text":"seen"}]},
					{"role":"user","content":"done"}
				],
				"tools":[{"name":"read","description":null,"input_schema":{"type":"object","properties":{}}}],
				"tool_choice":null,
				"metadata":null,
				"temperature":null,
				"top_p":null,
				"top_k":null,
				"thinking":null
			}`,
		},
		{
			name:   "gemini-null-optionals",
			format: "gemini",
			body: `{
				"contents":[{"role":"user","parts":[{"text":"look"},{"inlineData":{"mimeType":"image/png","data":"aGk="}}]}],
				"systemInstruction":null,
				"tools":[{"functionDeclarations":[{"name":"read","description":null,"parameters":{"type":"object","properties":{}}}]}],
				"toolConfig":null,
				"generationConfig":{"temperature":null,"topP":null,"topK":null,"maxOutputTokens":2048,"thinkingConfig":null},
				"safetySettings":null
			}`,
		},
		{
			name:   "responses-web-search-call-history",
			format: "openai-response",
			body: `{
				"input":[
					{"role":"user","content":[{"type":"input_text","text":"search"}]},
					{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"search","query":"latest docs"}},
					{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Here is the result."}],"status":"completed"},
					{"role":"user","content":[{"type":"input_text","text":"summarize"}]}
				],
				"tools":[{"type":"web_search"}]
			}`,
		},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			for _, route := range []struct{ model, native string }{{"wb/common", "openai"}, {"wb/claude-opus-5.5", "claude"}} {
				t.Run(route.native, func(t *testing.T) {
					if tc.name == "responses-input-file-data-claude-only" && route.native == "openai" {
						s := workbuddy.New()
						defer s.Close()
						auth, _ := discoverChatCapabilities(t, "workbuddy", "fix-review-shapes", chatCapabilityConfig)
						auditExpectUnsupported(t, s, auditStreamingRequestInput(auth, route.model, tc.format, []byte(tc.body)))
						return
					}
					s := workbuddy.New()
					defer s.Close()
					auth, _ := discoverChatCapabilities(t, "workbuddy", "fix-review-shapes", chatCapabilityConfig)
					_, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, route.model, tc.format, []byte(tc.body)), translationUpstream(route.native, "ok"), false)
					if err != nil {
						t.Fatalf("valid shape rejected on %s: %v", route.native, err)
					}
				})
			}
		})
	}
}

func TestFixProtocolReviewUnsupportedMediaIsRejected(t *testing.T) {
	cases := []struct {
		name, format, body string
	}{
		{"responses-input-file-id", "openai-response", `{"input":[{"role":"user","content":[{"type":"input_text","text":"read"},{"type":"input_file","file_id":"file-123"}]}]}`},
		{"responses-input-audio", "openai-response", `{"input":[{"role":"user","content":[{"type":"input_text","text":"transcribe"},{"type":"input_audio","input_audio":{"data":"aGk=","format":"wav"}}]}]}`},
		{"responses-input-video", "openai-response", `{"input":[{"role":"user","content":[{"type":"input_text","text":"watch"},{"type":"input_video","video_url":"https://example.com/a.mp4"}]}]}`},
		{"gemini-inline-audio", "gemini", `{"contents":[{"role":"user","parts":[{"text":"watch"},{"inlineData":{"mimeType":"audio/wav","data":"UklGRg=="}}]}]}`},
		{"gemini-inline-video", "gemini", `{"contents":[{"role":"user","parts":[{"text":"watch"},{"inlineData":{"mimeType":"video/mp4","data":"AAAAIGZ0eXA="}}]}]}`},
		{"gemini-inline-no-mime", "gemini", `{"contents":[{"role":"user","parts":[{"text":"read"},{"inlineData":{"data":"aGk="}}]}]}`},
		{"gemini-file-video", "gemini", `{"contents":[{"role":"user","parts":[{"text":"watch"},{"fileData":{"fileUri":"https://example.com/a.mp4","mimeType":"video/mp4"}}]}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, model := range []string{"wb/common", "wb/claude-opus-5.5"} {
				s := workbuddy.New()
				defer s.Close()
				auth, _ := discoverChatCapabilities(t, "workbuddy", "fix-review-shapes", chatCapabilityConfig)
				auditExpectUnsupported(t, s, auditStreamingRequestInput(auth, model, tc.format, []byte(tc.body)))
			}
		})
	}
}

func TestFixProtocolReviewCodexAdvanced(t *testing.T) {
	t.Run("shell-local-chat", func(t *testing.T) {
		body := `{
			"tools":[{"type":"shell","environment":{"type":"local"}}],
			"tool_choice":"auto",
			"input":[
				{"role":"user","content":[{"type":"input_text","text":"run"}]},
				{"type":"shell_call","call_id":"call_shell","status":"completed","action":{"commands":["echo ok"]}},
				{"type":"shell_call_output","call_id":"call_shell","output":[{"stdout":"ok\n","stderr":"","outcome":{"type":"exit","exit_code":0}}]},
				{"role":"user","content":[{"type":"input_text","text":"done"}]}
			]
		}`
		s := workbuddy.New()
		defer s.Close()
		auth, _ := discoverChatCapabilities(t, "workbuddy", "fix-shapes", chatCapabilityConfig)
		sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, "wb/common", "openai-response", []byte(body)), translationUpstream("openai", "ok"), false)
		if err != nil {
			t.Fatalf("shell-local Chat request rejected: %v", err)
		}
		raw := auditUpstreamRaw(t, sent, "openai")
		if !strings.Contains(raw, "echo ok") || !strings.Contains(raw, "call_shell") {
			t.Fatalf("shell history missing upstream: %s", raw)
		}
	})
	t.Run("tool-search-client-chat", func(t *testing.T) {
		body := `{
			"tools":[
				{"type":"function","name":"exec_command","parameters":{"type":"object","properties":{"cmd":{"type":"string"}}}},
				{"type":"tool_search","execution":"client","description":"Search deferred tools","parameters":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}}
			],
			"input":[
				{"type":"message","role":"user","content":[{"type":"input_text","text":"list calendars"}]},
				{"type":"tool_search_call","call_id":"call_ts1","status":"completed","execution":"client","arguments":{"query":"calendar"}},
				{"type":"tool_search_output","call_id":"call_ts1","status":"completed","execution":"client","tools":[{"type":"namespace","name":"mcp__demo__cal","description":"Calendar","tools":[{"type":"function","name":"_list","description":"List calendars","defer_loading":true,"parameters":{"type":"object","properties":{}}}]}]}
			]
		}`
		s := workbuddy.New()
		defer s.Close()
		auth, _ := discoverChatCapabilities(t, "workbuddy", "fix-shapes", chatCapabilityConfig)
		sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, "wb/common", "openai-response", []byte(body)), translationUpstream("openai", "ok"), false)
		if err != nil {
			t.Fatalf("client tool_search Chat request rejected: %v", err)
		}
		raw := auditUpstreamRaw(t, sent, "openai")
		if !strings.Contains(raw, "tool_search") || !strings.Contains(raw, "call_ts1") {
			t.Fatalf("tool search history missing upstream: %s", raw)
		}
	})
	t.Run("shell-declaration-only-claude", func(t *testing.T) {
		body := `{"tools":[{"type":"shell","environment":{"type":"local"}},{"type":"function","name":"read","parameters":{"type":"object","properties":{}}}],"input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]}]}`
		s := workbuddy.New()
		defer s.Close()
		auth, _ := discoverChatCapabilities(t, "workbuddy", "fix-shapes", chatCapabilityConfig)
		_, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, "wb/claude-opus-5.5", "openai-response", []byte(body)), translationUpstream("claude", "ok"), false)
		if err != nil {
			t.Fatalf("shell declaration only Claude request rejected: %v", err)
		}
	})
	t.Run("tool-search-client-declaration-only-claude", func(t *testing.T) {
		body := `{"tools":[{"type":"tool_search","execution":"client"},{"type":"function","name":"read","parameters":{"type":"object","properties":{}}}],"input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]}]}`
		s := workbuddy.New()
		defer s.Close()
		auth, _ := discoverChatCapabilities(t, "workbuddy", "fix-shapes", chatCapabilityConfig)
		_, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, "wb/claude-opus-5.5", "openai-response", []byte(body)), translationUpstream("claude", "ok"), false)
		if err != nil {
			t.Fatalf("client tool_search declaration-only Claude request rejected: %v", err)
		}
	})
	t.Run("gemini-dynamic-thinking-budget", func(t *testing.T) {
		for _, route := range []struct{ model, native string }{{"wb/common", "openai"}, {"wb/claude-opus-5.5", "claude"}} {
			s := workbuddy.New()
			body := `{"contents":[{"role":"user","parts":[{"text":"think"}]}],"generationConfig":{"thinkingConfig":{"includeThoughts":true,"thinkingBudget":-1}}}`
			auth, _ := discoverChatCapabilities(t, "workbuddy", "fix-shapes", chatCapabilityConfig)
			_, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, route.model, "gemini", []byte(body)), translationUpstream(route.native, "ok"), false)
			s.Close()
			if err != nil {
				t.Fatalf("dynamic Gemini thinking budget rejected on %s: %v", route.native, err)
			}
		}
	})
}

func TestFixProtocolReviewNonStringToolArguments(t *testing.T) {
	responses := `{"input":[{"role":"user","content":[{"type":"input_text","text":"run"}]},{"type":"function_call","call_id":"call_num","name":"no_args","arguments":123},{"type":"function_call_output","call_id":"call_num","output":"ok"},{"role":"user","content":[{"type":"input_text","text":"done"}]}],"tools":[{"type":"function","name":"no_args","parameters":{"type":"object","properties":{}}}]}`
	openai := `{"messages":[{"role":"user","content":"run"},{"role":"assistant","content":null,"tool_calls":[{"id":"call_num","type":"function","function":{"name":"no_args","arguments":123}}]},{"role":"tool","tool_call_id":"call_num","content":"ok"},{"role":"user","content":"done"}],"tools":[{"type":"function","function":{"name":"no_args","parameters":{"type":"object","properties":{}}}}]}`
	for name, tc := range map[string]struct{ format, body string }{"responses": {"openai-response", responses}, "openai": {"openai", openai}} {
		t.Run(name, func(t *testing.T) {
			for _, route := range []struct{ model, native string }{{"wb/common", "openai"}, {"wb/claude-opus-5.5", "claude"}} {
				t.Run(route.native, func(t *testing.T) {
					s := workbuddy.New()
					defer s.Close()
					auth, _ := discoverChatCapabilities(t, "workbuddy", "fix-review-shapes", chatCapabilityConfig)
					sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, route.model, tc.format, []byte(tc.body)), translationUpstream(route.native, "ok"), false)
					if err != nil {
						t.Fatalf("non-string historical arguments rejected on %s: %v", route.native, err)
					}
					raw := auditUpstreamRaw(t, sent, route.native)
					if !strings.Contains(raw, "123") {
						t.Fatalf("historical argument value lost on %s: %s", route.native, raw)
					}
				})
			}
		})
	}
}
