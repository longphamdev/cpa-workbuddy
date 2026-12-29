package workbuddy_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"cpa-workbuddy/internal/workbuddy"
)

func TestRoundRobinConfigDefaultsYAMLAndJSON(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	t.Setenv(workbuddy.ConfigPathEnv, cfgPath)

	s := workbuddy.New()
	defer s.Close()
	if s.Config().RoundRobin || s.RoundRobinEnabled() {
		t.Fatalf("round_robin must default to false: %+v", s.Config())
	}
	if cfg, err := workbuddy.ParseConfigYAML(nil); err != nil || cfg.RoundRobin {
		t.Fatalf("empty YAML round_robin = %+v, err=%v", cfg.RoundRobin, err)
	}
	if cfg, err := workbuddy.ParseConfigYAML([]byte("round_robin: true\n")); err != nil || !cfg.RoundRobin {
		t.Fatalf("YAML round_robin true = %+v, err=%v", cfg.RoundRobin, err)
	}
	if err := s.Reconfigure([]byte("round_robin: true\n")); err != nil || !s.RoundRobinEnabled() {
		t.Fatalf("Reconfigure round_robin true: enabled=%v err=%v", s.RoundRobinEnabled(), err)
	}
	if err := s.Reconfigure([]byte("round_robin: false\n")); err != nil || s.RoundRobinEnabled() {
		t.Fatalf("Reconfigure round_robin false: enabled=%v err=%v", s.RoundRobinEnabled(), err)
	}

	cfg := workbuddy.DefaultPluginConfig()
	cfg.RoundRobin = true
	if err := s.UpdateConfig(cfg); err != nil {
		t.Fatalf("UpdateConfig true: %v", err)
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil || !strings.Contains(string(raw), `"round_robin": true`) {
		t.Fatalf("persisted JSON true = %s, err=%v", raw, err)
	}
	reloaded := workbuddy.New()
	defer reloaded.Close()
	if !reloaded.RoundRobinEnabled() {
		t.Fatalf("reloaded JSON round_robin true was not applied: %+v", reloaded.Config())
	}
	cfg.RoundRobin = false
	if err := reloaded.UpdateConfig(cfg); err != nil {
		t.Fatalf("UpdateConfig false: %v", err)
	}
	raw, err = os.ReadFile(cfgPath)
	if err != nil || !strings.Contains(string(raw), `"round_robin": false`) {
		t.Fatalf("persisted JSON false = %s, err=%v", raw, err)
	}
	again := workbuddy.New()
	defer again.Close()
	if again.RoundRobinEnabled() {
		t.Fatalf("reloaded JSON round_robin false was not applied: %+v", again.Config())
	}
}

func TestRoundRobinConfigFieldAndPanelSettings(t *testing.T) {
	foundField := false
	for _, field := range workbuddy.ConfigFields() {
		if field.Name == "round_robin" {
			foundField = field.Type == "boolean" && field.Default == false && strings.Contains(field.Description, "Restart CPA")
		}
	}
	if !foundField {
		t.Fatalf("ConfigFields missing round_robin boolean default false: %+v", workbuddy.ConfigFields())
	}
	html := string(workbuddy.PanelHTML())
	for _, want := range []string{`id="cfgRoundRobin"`, `round_robin: el("cfgRoundRobin").checked`, `apply("round_robin", "cfgRoundRobin", "checked")`} {
		if !strings.Contains(html, want) {
			t.Fatalf("panel missing round-robin settings handling %q", want)
		}
	}

	path := filepath.Join(t.TempDir(), "config.json")
	s := workbuddy.New()
	defer s.Close()
	if err := s.SetConfigPath(path); err != nil {
		t.Fatal(err)
	}
	settingsPath := "/v0/management/plugins/cpa-workbuddy/settings"
	for _, enabled := range []bool{true, false} {
		body, _ := json.Marshal(map[string]any{"round_robin": enabled})
		res, err := s.HandleManagement(context.Background(), "cb", nil, http.MethodPut, settingsPath, nil, body, "test")
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("PUT /settings round_robin=%v: status=%d err=%v", enabled, res.StatusCode, err)
		}
		if got := s.RoundRobinEnabled(); got != enabled {
			t.Fatalf("after PUT /settings round_robin=%v, got %v", enabled, got)
		}
		res, err = s.HandleManagement(context.Background(), "cb", nil, http.MethodGet, settingsPath, nil, nil, "test")
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("GET /settings round_robin=%v: status=%d err=%v", enabled, res.StatusCode, err)
		}
		var payload struct {
			Config workbuddy.PluginConfig  `json:"config"`
			Fields []workbuddy.ConfigField `json:"fields"`
		}
		if err := json.Unmarshal(res.Body, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Config.RoundRobin != enabled {
			t.Fatalf("GET /settings round_robin = %v, want %v: %s", payload.Config.RoundRobin, enabled, res.Body)
		}
		if !strings.Contains(string(res.Body), `"round_robin"`) {
			t.Fatalf("GET /settings missing round_robin: %s", res.Body)
		}
	}
}
