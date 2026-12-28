package workbuddy_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"cpa-workbuddy/internal/workbuddy"
)

func round3ClaudeBody(t *testing.T, payload, format string) map[string]json.RawMessage {
	t.Helper()
	s := workbuddy.New()
	defer s.Close()
	auth := parsedIdentity(t, "workbuddy", "")
	sent, _, err := auditExecute(t, s, auditStreamingRequestInput(auth, "wb/claude-sonnet-5.5", format, []byte(payload)), translationUpstream("claude", "ok"), false)
	if err != nil {
		t.Fatalf("Claude request %s: %v", payload, err)
	}
	return round2ClaudeBody(t, sent)
}

func round3ClaudeTools(t *testing.T, body map[string]json.RawMessage) []string {
	t.Helper()
	raw, exists := body["tools"]
	if !exists || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil
	}
	return round2ClaudeToolNames(t, body)
}

func round3AssertNoChoiceWithoutTools(t *testing.T, body map[string]json.RawMessage) {
	t.Helper()
	if tools := round3ClaudeTools(t, body); len(tools) != 0 {
		t.Fatalf("Claude tools = %v, want none", tools)
	}
	if raw := body["tool_choice"]; len(bytes.TrimSpace(raw)) != 0 && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		t.Fatalf("Claude tool_choice = %s, want absent without tools", raw)
	}
}

func TestRequestResponseAuditRound3ClaudeToolChoiceRequiresTools(t *testing.T) {
	chatTools := `[{"type":"function","function":{"name":"read"}},{"type":"function","function":{"name":"write"}}]`
	respTools := `[{"type":"function","name":"read"},{"type":"function","name":"write"}]`
	gemTools := `[{"functionDeclarations":[{"name":"read"},{"name":"write"}]}]`

	noTools := []struct{ name, format, payload string }{
		{"chat-none", "openai", `{"messages":[{"role":"user","content":"go"}],"tool_choice":"none"}`},
		{"chat-auto", "openai", `{"messages":[{"role":"user","content":"go"}],"tool_choice":"auto"}`},
		{"chat-required", "openai", `{"messages":[{"role":"user","content":"go"}],"tool_choice":"required"}`},
		{"resp-none", "openai-response", `{"input":"go","tool_choice":"none"}`},
		{"resp-obj-none", "openai-response", `{"input":"go","tool_choice":{"type":"none"}}`},
		{"resp-auto", "openai-response", `{"input":"go","tool_choice":"auto"}`},
		{"resp-obj-auto", "openai-response", `{"input":"go","tool_choice":{"type":"auto"}}`},
		{"resp-required", "openai-response", `{"input":"go","tool_choice":"required"}`},
		{"resp-obj-required", "openai-response", `{"input":"go","tool_choice":{"type":"required"}}`},
		{"gem-none", "gemini", `{"contents":[{"role":"user","parts":[{"text":"go"}]}],"toolConfig":{"functionCallingConfig":{"mode":"NONE"}}}`},
		{"gem-auto", "gemini", `{"contents":[{"role":"user","parts":[{"text":"go"}]}],"toolConfig":{"functionCallingConfig":{"mode":"AUTO"}}}`},
		{"gem-any", "gemini", `{"contents":[{"role":"user","parts":[{"text":"go"}]}],"toolConfig":{"functionCallingConfig":{"mode":"ANY"}}}`},
		{"gem-any-allowed", "gemini", `{"contents":[{"role":"user","parts":[{"text":"go"}]}],"toolConfig":{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["read"]}}}`},
		{"chat-allowed-empty", "openai", `{"messages":[{"role":"user","content":"go"}],"tool_choice":{"type":"allowed_tools","allowed_tools":{"mode":"auto","tools":[]}}}`},
		{"chat-allowed-miss", "openai", `{"messages":[{"role":"user","content":"go"}],"tool_choice":{"type":"allowed_tools","allowed_tools":{"mode":"auto","tools":[{"type":"function","function":{"name":"read"}}]}}}`},
		{"resp-allowed-empty", "openai-response", `{"input":"go","tool_choice":{"type":"allowed_tools","mode":"auto","tools":[]}}`},
		{"resp-allowed-miss", "openai-response", `{"input":"go","tool_choice":{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"read"}]}}`},
	}
	for _, tc := range noTools {
		t.Run("no-tools/"+tc.name, func(t *testing.T) {
			round3AssertNoChoiceWithoutTools(t, round3ClaudeBody(t, tc.payload, tc.format))
		})
	}

	allowedMiss := []struct{ name, format, payload string }{
		{"chat-allowed-empty", "openai", `{"messages":[{"role":"user","content":"go"}],"tools":` + chatTools + `,"tool_choice":{"type":"allowed_tools","allowed_tools":{"mode":"auto","tools":[]}}}`},
		{"chat-allowed-miss", "openai", `{"messages":[{"role":"user","content":"go"}],"tools":` + chatTools + `,"tool_choice":{"type":"allowed_tools","allowed_tools":{"mode":"required","tools":[{"type":"function","function":{"name":"nope"}}]}}}`},
		{"resp-allowed-empty", "openai-response", `{"input":"go","tools":` + respTools + `,"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[]}}`},
		{"resp-allowed-miss", "openai-response", `{"input":"go","tools":` + respTools + `,"tool_choice":{"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"nope"}]}}`},
	}
	for _, tc := range allowedMiss {
		t.Run("allowed-miss/"+tc.name, func(t *testing.T) {
			body := round3ClaudeBody(t, tc.payload, tc.format)
			got := round3ClaudeTools(t, body)
			if len(got) != 2 || got[0] != "read" || got[1] != "write" {
				t.Fatalf("Claude tools = %v, want declared tools retained", got)
			}
			round2AssertClaudeToolChoice(t, body, "none", "")
		})
	}

	t.Run("declared-tools-none-retained", func(t *testing.T) {
		for _, tc := range []struct{ name, format, payload string }{
			{"chat", "openai", `{"messages":[{"role":"user","content":"go"}],"tools":` + chatTools + `,"tool_choice":"none"}`},
			{"resp", "openai-response", `{"input":"go","tools":` + respTools + `,"tool_choice":"none"}`},
			{"gem", "gemini", `{"contents":[{"role":"user","parts":[{"text":"go"}]}],"tools":` + gemTools + `,"toolConfig":{"functionCallingConfig":{"mode":"NONE"}}}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				body := round3ClaudeBody(t, tc.payload, tc.format)
				if got := round3ClaudeTools(t, body); len(got) != 2 || got[0] != "read" || got[1] != "write" {
					t.Fatalf("Claude tools = %v, want declared tools retained", got)
				}
				round2AssertClaudeToolChoice(t, body, "none", "")
			})
		}
	})

	for _, tc := range []struct{ name, format, payload string }{
		{"chat-auto", "openai", `{"messages":[{"role":"user","content":"go"}],"tools":` + chatTools + `,"tool_choice":"auto"}`},
		{"resp-auto", "openai-response", `{"input":"go","tools":` + respTools + `,"tool_choice":"auto"}`},
		{"gem-auto", "gemini", `{"contents":[{"role":"user","parts":[{"text":"go"}]}],"tools":` + gemTools + `,"toolConfig":{"functionCallingConfig":{"mode":"AUTO"}}}`},
	} {
		t.Run("declared-tools-auto-retained/"+tc.name, func(t *testing.T) {
			body := round3ClaudeBody(t, tc.payload, tc.format)
			if got := round3ClaudeTools(t, body); len(got) != 2 {
				t.Fatalf("Claude tools = %v, want declared tools retained", got)
			}
			round2AssertClaudeToolChoice(t, body, "auto", "")
		})
	}

	for _, payload := range []string{
		`{"input":"go","tools":` + respTools + `,"tool_choice":"none"}`,
		`{"input":"go","tools":` + respTools + `,"tool_choice":{"type":"none"}}`,
	} {
		t.Run("declared-tools-responses-none-retained/"+payload, func(t *testing.T) {
			body := round3ClaudeBody(t, payload, "openai-response")
			if got := round3ClaudeTools(t, body); len(got) != 2 {
				t.Fatalf("Claude tools = %v, want declared tools retained", got)
			}
			round2AssertClaudeToolChoice(t, body, "none", "")
		})
	}
}

func TestRequestResponseAuditRound3ResponsesAllowedToolsShortNames(t *testing.T) {
	run := func(t *testing.T, payload string) map[string]json.RawMessage {
		t.Helper()
		return round3ClaudeBody(t, payload, "openai-response")
	}
	long := strings.Repeat("a", 64)
	nameA, nameB := long+"one", long+"two"
	collisionTools := `[{"type":"function","name":"` + nameA + `"},{"type":"function","name":"` + nameB + `"}]`

	plain := run(t, `{"input":"go","tools":`+collisionTools+`}`)
	allTools := round3ClaudeTools(t, plain)
	if len(allTools) != 2 || allTools[0] == "" || allTools[1] == "" || allTools[0] == allTools[1] {
		t.Fatalf("collision Claude tools = %v, want two distinct translated names", allTools)
	}
	for _, tc := range []struct {
		name, allowed, want string
	}{
		{"first", nameA, allTools[0]},
		{"second", nameB, allTools[1]},
	} {
		t.Run("collision-"+tc.name, func(t *testing.T) {
			payload := `{"input":"go","tools":` + collisionTools + `,"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"` + tc.allowed + `"}]}}`
			body := run(t, payload)
			if got := round3ClaudeTools(t, body); len(got) != 1 || got[0] != tc.want {
				t.Fatalf("Claude allowed tools = %v, want only %q", got, tc.want)
			}
			round2AssertClaudeToolChoice(t, body, "auto", "")
		})
	}

	dotTools := `[{"type":"function","name":"read.file"},{"type":"function","name":"write.file"}]`
	dotPlain := round3ClaudeTools(t, run(t, `{"input":"go","tools":`+dotTools+`}`))
	if len(dotPlain) != 2 || dotPlain[0] != "read_file" || dotPlain[1] != "write_file" {
		t.Fatalf("dot Claude tools = %v, want read_file/write_file", dotPlain)
	}
	dotAllowed := run(t, `{"input":"go","tools":`+dotTools+`,"tool_choice":{"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"read.file"}]}}`)
	if got := round3ClaudeTools(t, dotAllowed); len(got) != 1 || got[0] != dotPlain[0] {
		t.Fatalf("Claude dot allowed tools = %v, want only %q", got, dotPlain[0])
	}
	round2AssertClaudeToolChoice(t, dotAllowed, "any", "")
}
