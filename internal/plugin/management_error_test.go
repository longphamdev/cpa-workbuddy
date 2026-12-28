package plugin_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"cpa-workbuddy/internal/plugin"
)

// CPA forwards a normal management response unchanged but replaces a failed
// envelope with its own 502 text, so errors must use the former.
func TestManagementErrorsReachThePanel(t *testing.T) {
	runtime := plugin.NewWithHost(func(string, []byte) ([]byte, error) { return nil, errors.New("host is down") })
	defer runtime.Shutdown()
	runtime.Handle("plugin.register", []byte(`{"schema_version":10}`))
	for _, tc := range []struct {
		method, path, body, message string
		status                      int
	}{
		{"POST", "/transfer/preview", `{"text":"{"}`, "transfer file is not valid JSON", 400},
		{"PUT", "/settings", `{"auto_checkin_time":"25:00"}`, "auto_checkin_time", 400},
		{"GET", "/dashboard", ``, "cannot list credentials", 503},
	} {
		raw, err := json.Marshal(map[string]any{"Method": tc.method, "Path": "/v0/management/plugins/cpa-workbuddy" + tc.path, "Body": []byte(tc.body)})
		if err != nil {
			t.Fatal(err)
		}
		var reply struct {
			OK     bool
			Result struct {
				StatusCode int
				Headers    map[string][]string
				Body       []byte
			}
		}
		var body struct{ Error, Message string }
		response := runtime.Handle("management.handle", raw)
		if err := json.Unmarshal(response, &reply); err != nil {
			t.Fatal(err)
		}
		if !reply.OK || json.Unmarshal(reply.Result.Body, &body) != nil || reply.Result.StatusCode != tc.status || body.Error == "" || !strings.Contains(body.Message, tc.message) {
			t.Errorf("%s %s: %s; want HTTP %d with %q", tc.method, tc.path, response, tc.status, tc.message)
		}
	}
}
