package plugin_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"cpa-workbuddy/internal/plugin"
)

// The last save attempt for a rotated token must run while the host still
// accepts callbacks, before quiesce or shutdown returns to the host.
func TestAudit4RuntimeCloseFlushUsesHostCallbacks(t *testing.T) {
	for _, method := range []string{"plugin.quiesce", "plugin.shutdown"} {
		t.Run(method, func(t *testing.T) {
			now := time.Now().UTC()
			rawCredential, err := json.Marshal(map[string]any{
				"provider": "workbuddy", "type": "workbuddy", "credential_type": "browser", "version": 1,
				"site": "workbuddy", "uid": "runtime-flush", "display_name": "Runtime Flush",
				"access_token": "access-1", "refresh_token": "refresh-1",
				"expires_at":         now.Add(time.Minute).Format(time.RFC3339Nano),
				"refresh_expires_at": now.Add(24 * time.Hour).Format(time.RFC3339Nano),
			})
			if err != nil {
				t.Fatal(err)
			}
			var state struct {
				raw     []byte
				allow   bool
				saves   int
				stopped bool
				after   int
			}
			state.raw = rawCredential
			host := func(callMethod string, raw []byte) ([]byte, error) {
				if state.stopped {
					state.after++
				}
				switch callMethod {
				case "host.auth.list":
					return json.Marshal(map[string]any{"ok": true, "result": map[string]any{"files": []map[string]any{{
						"id": "runtime-flush-id", "auth_index": "workbuddy-a", "name": "workbuddy-a.json",
						"provider": "workbuddy", "type": "workbuddy",
					}}}})
				case "host.auth.get":
					return json.Marshal(map[string]any{"ok": true, "result": map[string]any{
						"auth_index": "workbuddy-a", "name": "workbuddy-a.json", "path": "/tmp/workbuddy-a.json",
						"json": json.RawMessage(state.raw),
					}})
				case "host.auth.save":
					state.saves++
					if !state.allow {
						return nil, errors.New("isolated save failure")
					}
					var req struct {
						Name string          `json:"name"`
						JSON json.RawMessage `json:"json"`
					}
					if err := json.Unmarshal(raw, &req); err != nil {
						return nil, err
					}
					state.raw = append([]byte(nil), req.JSON...)
					return []byte(`{"ok":true,"result":{}}`), nil
				case "host.log":
					return []byte(`{"ok":true,"result":{}}`), nil
				case "host.http.do":
					var req struct {
						URL string `json:"url"`
					}
					if err := json.Unmarshal(raw, &req); err != nil {
						return nil, err
					}
					switch {
					case strings.HasSuffix(req.URL, "/v2/plugin/auth/token/refresh"):
						return audit3HTTPResponse(200, map[string]any{
							"accessToken": "access-2", "refreshToken": "refresh-2",
							"expiresIn": 3600, "refreshExpiresIn": 7200,
						})
					case strings.HasSuffix(req.URL, "/billing/meter/get-user-resource-summary"):
						return audit3HTTPResponse(200, json.RawMessage(`{"IsPaidUser":false,"CreditGroups":[{"Kind":"plan_base","CycleTotalCapacity":"500","CycleUsedCapacity":"100","CycleRemainCapacity":"400"}]}`))
					case strings.HasSuffix(req.URL, "/billing/meter/get-user-resource-paid-packages"), strings.HasSuffix(req.URL, "/billing/meter/get-user-resource-free-packages"):
						return audit3HTTPResponse(200, json.RawMessage(`{"Accounts":[],"TotalCount":0}`))
					}
					return nil, errors.New("unexpected HTTP endpoint")
				default:
					return nil, errors.New("unexpected callback: " + callMethod)
				}
			}
			runtime := plugin.NewWithHost(host)
			defer runtime.Shutdown()
			if reply := runtime.Handle("plugin.register", []byte(`{"schema_version":10}`)); !strings.Contains(string(reply), `"ok":true`) {
				t.Fatalf("register failed: %s", reply)
			}
			reply := runtime.Handle("quota.fetch", []byte(`{"auth_index":"workbuddy-a","host_callback_id":"audit4"}`))
			if !strings.Contains(string(reply), `"ok":true`) {
				t.Fatalf("quota.fetch failed: %s", reply)
			}
			before := state.saves
			state.allow = true
			closeReply := runtime.Handle(method, []byte(`{}`))
			if !strings.Contains(string(closeReply), `"ok":true`) {
				t.Fatalf("%s failed: %s", method, closeReply)
			}
			if state.saves <= before {
				t.Fatalf("%s made no last save attempt: before=%d after=%d", method, before, state.saves)
			}
			var stored map[string]any
			if err := json.Unmarshal(state.raw, &stored); err != nil {
				t.Fatal(err)
			}
			if stored["access_token"] != "access-2" || stored["refresh_token"] != "refresh-2" {
				t.Fatalf("%s lost the rotated token: %+v", method, stored)
			}
			state.stopped = true
			if method == "plugin.shutdown" {
				runtime.Shutdown()
			}
			if state.after != 0 {
				t.Fatalf("%s called the host after returning: %d callbacks", method, state.after)
			}
		})
	}
}
