package plugin_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sync"
	"testing"

	"cpa-workbuddy/internal/plugin"
)

func schedulerConfigYAML(enabled bool) string {
	return base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "round_robin: %t\n", enabled))
}

func schedulerRPC(t *testing.T, runtime *plugin.Runtime, method string, payload any) map[string]json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var response map[string]json.RawMessage
	if err := json.Unmarshal(runtime.Handle(method, raw), &response); err != nil {
		t.Fatal(err)
	}
	return response
}

func registerSchedulerRuntime(t *testing.T, enabled bool) (*plugin.Runtime, map[string]json.RawMessage) {
	t.Helper()
	runtime := plugin.New()
	response := schedulerRPC(t, runtime, "plugin.register", map[string]any{
		"schema_version": 10,
		"config_yaml":    schedulerConfigYAML(enabled),
	})
	if string(response["ok"]) != "true" {
		t.Fatalf("register failed: %s", response)
	}
	var registration struct {
		Capabilities map[string]json.RawMessage `json:"capabilities"`
	}
	if err := json.Unmarshal(response["result"], &registration); err != nil {
		t.Fatal(err)
	}
	return runtime, registration.Capabilities
}

type schedulerPickTestResponse struct {
	AuthID          string `json:"AuthID"`
	DelegateBuiltin string `json:"DelegateBuiltin"`
	Handled         bool   `json:"Handled"`
}

func callSchedulerPick(t *testing.T, runtime *plugin.Runtime, req map[string]any) schedulerPickTestResponse {
	t.Helper()
	response := schedulerRPC(t, runtime, "scheduler.pick", req)
	if string(response["ok"]) != "true" {
		t.Fatalf("scheduler.pick failed: %s", response)
	}
	var result schedulerPickTestResponse
	if err := json.Unmarshal(response["result"], &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func schedulerErrorCode(t *testing.T, response map[string]json.RawMessage) string {
	t.Helper()
	if string(response["ok"]) != "false" {
		t.Fatalf("expected error response, got %s", response)
	}
	var detail struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(response["error"], &detail); err != nil {
		t.Fatal(err)
	}
	return detail.Code
}

func TestSchedulerCapabilityEnabledAndRouting(t *testing.T) {
	runtime, capabilities := registerSchedulerRuntime(t, true)
	defer runtime.Shutdown()
	if string(capabilities["scheduler"]) != "true" {
		t.Fatalf("scheduler capability = %s, want true", capabilities["scheduler"])
	}

	accepted := callSchedulerPick(t, runtime, map[string]any{
		"Provider":  "workbuddy",
		"Providers": []string{"workbuddy"},
		"Candidates": []map[string]any{
			{"ID": "wb-a", "Provider": "workbuddy", "Priority": 10},
			{"ID": "wb-b", "Provider": "workbuddy", "Priority": 10},
		},
	})
	if !accepted.Handled || accepted.DelegateBuiltin != "round-robin" || accepted.AuthID != "" {
		t.Fatalf("pure WorkBuddy decision = %+v, want delegated round-robin", accepted)
	}

	mixedDispatcher := callSchedulerPick(t, runtime, map[string]any{
		"Provider":  "",
		"Providers": []string{"workbuddy"},
		"Candidates": []map[string]any{
			{"ID": "wb-a", "Provider": "workbuddy", "Priority": 10},
			{"ID": "wb-b", "Provider": "workbuddy", "Priority": 10},
		},
	})
	if !mixedDispatcher.Handled || mixedDispatcher.DelegateBuiltin != "round-robin" || mixedDispatcher.AuthID != "" {
		t.Fatalf("pure mixed-dispatcher WorkBuddy decision = %+v, want delegated round-robin", mixedDispatcher)
	}

	declined := []struct {
		name string
		req  map[string]any
	}{
		{
			name: "other provider",
			req: map[string]any{
				"Provider":   "openai",
				"Providers":  []string{"openai"},
				"Candidates": []map[string]any{{"ID": "o-a", "Provider": "openai"}},
			},
		},
		{
			name: "mixed route",
			req: map[string]any{
				"Provider":  "",
				"Providers": []string{"workbuddy", "openai"},
				"Candidates": []map[string]any{
					{"ID": "wb-a", "Provider": "workbuddy"},
					{"ID": "o-a", "Provider": "openai"},
				},
			},
		},
		{
			name: "mixed providers despite workbuddy primary",
			req: map[string]any{
				"Provider":  "workbuddy",
				"Providers": []string{"workbuddy", "openai"},
				"Candidates": []map[string]any{
					{"ID": "wb-a", "Provider": "workbuddy"},
				},
			},
		},
		{
			name: "workbuddy route with non-workbuddy candidate",
			req: map[string]any{
				"Provider":  "workbuddy",
				"Providers": []string{"workbuddy"},
				"Candidates": []map[string]any{
					{"ID": "wb-a", "Provider": "workbuddy"},
					{"ID": "o-a", "Provider": "openai"},
				},
			},
		},
		{
			name: "workbuddy-ai credential provider is not workbuddy",
			req: map[string]any{
				"Provider":   "workbuddy",
				"Providers":  []string{"workbuddy"},
				"Candidates": []map[string]any{{"ID": "wb-ai", "Provider": "workbuddy-ai"}},
			},
		},
		{
			name: "empty provider without explicit providers",
			req: map[string]any{
				"Provider":   "",
				"Providers":  []string{},
				"Candidates": []map[string]any{{"ID": "wb-a", "Provider": "workbuddy"}},
			},
		},
		{
			name: "empty candidates",
			req: map[string]any{
				"Provider":   "workbuddy",
				"Providers":  []string{"workbuddy"},
				"Candidates": []map[string]any{},
			},
		},
	}
	for _, tc := range declined {
		t.Run(tc.name, func(t *testing.T) {
			got := callSchedulerPick(t, runtime, tc.req)
			if got.Handled || got.DelegateBuiltin != "" || got.AuthID != "" {
				t.Fatalf("decision = %+v, want unhandled decline", got)
			}
		})
	}

	reconfigured := schedulerRPC(t, runtime, "plugin.reconfigure", map[string]any{
		"schema_version": 10,
		"config_yaml":    schedulerConfigYAML(false),
	})
	if string(reconfigured["ok"]) != "true" {
		t.Fatalf("reconfigure off failed: %s", reconfigured)
	}
	disabled := callSchedulerPick(t, runtime, map[string]any{
		"Provider":   "workbuddy",
		"Providers":  []string{"workbuddy"},
		"Candidates": []map[string]any{{"ID": "wb-a", "Provider": "workbuddy"}},
	})
	if disabled.Handled || disabled.DelegateBuiltin != "" || disabled.AuthID != "" {
		t.Fatalf("decision after disabling = %+v, want unhandled decline", disabled)
	}
}

func TestSchedulerDisabledDoesNotRegisterOrHandle(t *testing.T) {
	runtime := plugin.New()
	defer runtime.Shutdown()
	pre := schedulerRPC(t, runtime, "scheduler.pick", map[string]any{})
	if code := schedulerErrorCode(t, pre); code != "not_registered" {
		t.Fatalf("pre-register scheduler.pick code = %q, want not_registered", code)
	}

	response := schedulerRPC(t, runtime, "plugin.register", map[string]any{
		"schema_version": 10,
		"config_yaml":    schedulerConfigYAML(false),
	})
	if string(response["ok"]) != "true" {
		t.Fatalf("register failed: %s", response)
	}
	var registration struct {
		Capabilities map[string]json.RawMessage `json:"capabilities"`
	}
	if err := json.Unmarshal(response["result"], &registration); err != nil {
		t.Fatal(err)
	}
	if _, present := registration.Capabilities["scheduler"]; present {
		t.Fatalf("disabled registration advertised scheduler: %s", response)
	}
	disabled := callSchedulerPick(t, runtime, map[string]any{
		"Provider":   "workbuddy",
		"Providers":  []string{"workbuddy"},
		"Candidates": []map[string]any{{"ID": "wb-a", "Provider": "workbuddy"}},
	})
	if disabled.Handled || disabled.DelegateBuiltin != "" || disabled.AuthID != "" {
		t.Fatalf("disabled decision = %+v, want unhandled decline", disabled)
	}
}

func TestSchedulerParallelPicks(t *testing.T) {
	runtime, capabilities := registerSchedulerRuntime(t, true)
	defer runtime.Shutdown()
	if string(capabilities["scheduler"]) != "true" {
		t.Fatalf("scheduler capability = %s, want true", capabilities["scheduler"])
	}
	request, err := json.Marshal(map[string]any{
		"Provider":  "workbuddy",
		"Providers": []string{"workbuddy"},
		"Candidates": []map[string]any{
			{"ID": "wb-a", "Provider": "workbuddy"},
			{"ID": "wb-b", "Provider": "workbuddy"},
			{"ID": "wb-c", "Provider": "workbuddy"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	const workers = 48
	const iterations = 8
	var wg sync.WaitGroup
	failures := make(chan string, workers*iterations)
	for range workers {
		wg.Go(func() {
			for range iterations {
				var envelope struct {
					OK     bool `json:"ok"`
					Result struct {
						Handled         bool   `json:"Handled"`
						DelegateBuiltin string `json:"DelegateBuiltin"`
					} `json:"result"`
				}
				if err := json.Unmarshal(runtime.Handle("scheduler.pick", request), &envelope); err != nil {
					failures <- err.Error()
					continue
				}
				if !envelope.OK || !envelope.Result.Handled || envelope.Result.DelegateBuiltin != "round-robin" {
					failures <- fmt.Sprintf("unexpected response: %+v", envelope)
				}
			}
		})
	}
	wg.Wait()
	close(failures)
	for failure := range failures {
		t.Fatal(failure)
	}
}

func TestSchedulerLifecycle(t *testing.T) {
	runtime, _ := registerSchedulerRuntime(t, true)
	request := map[string]any{
		"Provider":   "workbuddy",
		"Providers":  []string{"workbuddy"},
		"Candidates": []map[string]any{{"ID": "wb-a", "Provider": "workbuddy"}},
	}
	if got := callSchedulerPick(t, runtime, request); !got.Handled || got.DelegateBuiltin != "round-robin" {
		t.Fatalf("initial pick = %+v", got)
	}
	if response := schedulerRPC(t, runtime, "plugin.quiesce", map[string]any{}); string(response["ok"]) != "true" {
		t.Fatalf("quiesce failed: %s", response)
	}
	if code := schedulerErrorCode(t, schedulerRPC(t, runtime, "scheduler.pick", request)); code != "plugin_quiesced" {
		t.Fatalf("quiesced scheduler.pick code = %q, want plugin_quiesced", code)
	}
	if response := schedulerRPC(t, runtime, "plugin.reconfigure", map[string]any{
		"schema_version": 10,
		"config_yaml":    schedulerConfigYAML(true),
	}); string(response["ok"]) != "true" {
		t.Fatalf("reconfigure failed: %s", response)
	}
	if got := callSchedulerPick(t, runtime, request); !got.Handled || got.DelegateBuiltin != "round-robin" {
		t.Fatalf("pick after reconfigure = %+v", got)
	}
	if response := schedulerRPC(t, runtime, "plugin.shutdown", map[string]any{}); string(response["ok"]) != "true" {
		t.Fatalf("shutdown failed: %s", response)
	}
	if code := schedulerErrorCode(t, schedulerRPC(t, runtime, "scheduler.pick", request)); code != "plugin_shutdown" {
		t.Fatalf("shutdown scheduler.pick code = %q, want plugin_shutdown", code)
	}
}
