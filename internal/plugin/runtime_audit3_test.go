package plugin_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"cpa-workbuddy/internal/plugin"
	protocol "cpa-workbuddy/internal/workbuddy"
)

func audit3RPC(t *testing.T, runtime *plugin.Runtime, method string, request any) map[string]json.RawMessage {
	t.Helper()
	var raw []byte
	switch value := request.(type) {
	case string:
		raw = []byte(value)
	case []byte:
		raw = value
	default:
		var err error
		raw, err = json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
	}
	var reply map[string]json.RawMessage
	if err := json.Unmarshal(runtime.Handle(method, raw), &reply); err != nil {
		t.Fatalf("%s returned invalid JSON: %v", method, err)
	}
	return reply
}

func audit3ParseAuth(t *testing.T, runtime *plugin.Runtime, rawCredential []byte) protocol.AuthData {
	t.Helper()
	reply := audit3RPC(t, runtime, "auth.parse", map[string]any{"Provider": "workbuddy", "RawJSON": rawCredential})
	if string(reply["ok"]) != "true" {
		t.Fatalf("auth.parse failed: %v", reply["error"])
	}
	var parsed protocol.ParseResponse
	if err := json.Unmarshal(reply["result"], &parsed); err != nil {
		t.Fatal(err)
	}
	if !parsed.Handled {
		t.Fatal("auth.parse did not handle the browser credential")
	}
	return parsed.Auth
}

func audit3HTTPResponse(status int, data any) ([]byte, error) {
	body, err := json.Marshal(map[string]any{"code": 0, "data": data})
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"ok": true, "result": map[string]any{
		"StatusCode": status,
		"Headers":    map[string][]string{"Content-Type": {"application/json"}},
		"Body":       body,
	}})
}

// Quiescing the plugin while model.for_auth is in post-refresh discovery must
// still deliver the rotated token to CPA (and keep the last good model list).
func TestAudit3ModelForAuthQuiesceDuringDiscoveryPreservesAuthUpdate(t *testing.T) {
	for _, withSnapshot := range []bool{false, true} {
		name := "without-snapshot"
		if withSnapshot {
			name = "with-last-good-snapshot"
		}
		t.Run(name, func(t *testing.T) {
			var host func(string, []byte) ([]byte, error)
			runtime := plugin.NewWithHost(func(method string, raw []byte) ([]byte, error) {
				return host(method, raw)
			})
			defer runtime.Shutdown()
			register := audit3RPC(t, runtime, "plugin.register", `{"schema_version":10,"config_yaml":null}`)
			if string(register["ok"]) != "true" {
				t.Fatalf("register failed: %s", register["error"])
			}

			now := time.Now().UTC()
			rawMap := map[string]any{
				"provider": "workbuddy", "type": "workbuddy", "credential_type": "browser", "version": 1,
				"site": "workbuddy", "uid": "quiesce-user", "display_name": "Quiesce",
				"access_token": "access-1", "refresh_token": "refresh-1",
				"expires_at":         now.Add(time.Hour).Format(time.RFC3339Nano),
				"refresh_expires_at": now.Add(24 * time.Hour).Format(time.RFC3339Nano),
			}
			rawCredential, err := json.Marshal(rawMap)
			if err != nil {
				t.Fatal(err)
			}
			auth := audit3ParseAuth(t, runtime, rawCredential)

			blockConfig := false
			refreshes := 0
			entered := make(chan struct{})
			release := make(chan struct{})
			host = func(method string, raw []byte) ([]byte, error) {
				switch method {
				case "host.log":
					return []byte(`{"ok":true,"result":{}}`), nil
				case "host.http.operation_open":
					return nil, errors.New("unsupported")
				case "host.http.do":
					var req struct {
						URL     string              `json:"url"`
						Headers map[string][]string `json:"headers"`
					}
					if err := json.Unmarshal(raw, &req); err != nil {
						return nil, err
					}
					if strings.HasSuffix(req.URL, "/v2/plugin/auth/token/refresh") {
						if strings.Join(req.Headers["X-Refresh-Token"], "") != "refresh-1" {
							return json.Marshal(map[string]any{"ok": false, "error": map[string]any{"code": "invalid_grant"}})
						}
						refreshes++
						return audit3HTTPResponse(200, map[string]any{
							"accessToken": "access-2", "refreshToken": "refresh-2",
							"expiresIn": 3600, "refreshExpiresIn": 7200,
						})
					}
					if strings.HasSuffix(req.URL, "/v3/config") {
						if blockConfig {
							close(entered)
							<-release
							return nil, errors.New("config interrupted by quiesce")
						}
						return audit3HTTPResponse(200, json.RawMessage(`{"agents":[{"name":"cli","models":["hy4flash"]}],"models":[{"id":"hy4flash"}]}`))
					}
					return nil, errors.New("unexpected URL: " + req.URL)
				default:
					return nil, errors.New("unexpected callback: " + method)
				}
			}

			if withSnapshot {
				reply := audit3RPC(t, runtime, "model.for_auth", map[string]any{
					"AuthID": auth.ID, "AuthProvider": auth.Provider, "StorageJSON": auth.StorageJSON,
					"Metadata": auth.Metadata, "host_callback_id": "initial",
				})
				if string(reply["ok"]) != "true" {
					t.Fatalf("initial model.for_auth failed: %s", reply["error"])
				}
				var initial protocol.ModelResponse
				if err := json.Unmarshal(reply["result"], &initial); err != nil {
					t.Fatal(err)
				}
				if len(initial.Models) != 1 || initial.Models[0].ID != "wb/hy4flash" || initial.AuthUpdate.ID == "" {
					t.Fatalf("initial model response = %+v", initial)
				}
				var stored map[string]any
				if err := json.Unmarshal(initial.AuthUpdate.StorageJSON, &stored); err != nil {
					t.Fatal(err)
				}
				stored["expires_at"] = now.Add(time.Minute).Format(time.RFC3339Nano)
				rawCredential, err = json.Marshal(stored)
				if err != nil {
					t.Fatal(err)
				}
				auth = audit3ParseAuth(t, runtime, rawCredential)
			} else {
				rawMap["expires_at"] = now.Add(time.Minute).Format(time.RFC3339Nano)
				rawCredential, err = json.Marshal(rawMap)
				if err != nil {
					t.Fatal(err)
				}
				auth = audit3ParseAuth(t, runtime, rawCredential)
			}
			blockConfig = true

			type replyOutcome struct {
				reply []byte
			}
			modelDone := make(chan replyOutcome, 1)
			go func() {
				req, _ := json.Marshal(map[string]any{
					"AuthID": auth.ID, "AuthProvider": auth.Provider, "StorageJSON": auth.StorageJSON,
					"Metadata": auth.Metadata, "host_callback_id": "quiesce",
				})
				modelDone <- replyOutcome{runtime.Handle("model.for_auth", req)}
			}()
			<-entered

			quiesceDone := make(chan []byte, 1)
			go func() { quiesceDone <- runtime.Handle("plugin.quiesce", []byte("{}")) }()
			deadline := time.Now().Add(5 * time.Second)
			for !runtime.Quiesced() {
				if time.Now().After(deadline) {
					t.Fatal("runtime did not enter quiesced state")
				}
				time.Sleep(time.Millisecond)
			}
			close(release)

			var reply map[string]json.RawMessage
			if err := json.Unmarshal((<-modelDone).reply, &reply); err != nil {
				t.Fatal(err)
			}
			if string(reply["ok"]) != "true" {
				t.Fatalf("model.for_auth during quiesce lost the response: %s", reply)
			}
			var result protocol.ModelResponse
			if err := json.Unmarshal(reply["result"], &result); err != nil {
				t.Fatal(err)
			}
			if result.AuthUpdate.ID != auth.ID || result.AuthUpdate.Metadata["access_token"] != "access-2" || result.AuthUpdate.Metadata["refresh_token"] != "refresh-2" {
				t.Fatalf("CPA received stale AuthUpdate: %+v", result.AuthUpdate.Metadata)
			}
			if withSnapshot {
				if len(result.Models) != 1 || result.Models[0].ID != "wb/hy4flash" {
					t.Fatalf("CPA received models %+v, want last good wb/hy4flash", result.Models)
				}
			} else if result.Models == nil || len(result.Models) != 0 {
				t.Fatalf("without snapshot models should be an empty list, got %+v", result.Models)
			}
			quiesce := <-quiesceDone
			if !strings.Contains(string(quiesce), `"ok":true`) {
				t.Fatalf("quiesce failed: %s", quiesce)
			}
			if refreshes != 1 {
				t.Fatalf("upstream refreshes = %d, want 1", refreshes)
			}
		})
	}
}
