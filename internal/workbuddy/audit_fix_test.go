package workbuddy_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"cpa-workbuddy/internal/workbuddy"
)

func auditPanelRefreshAuth(t *testing.T, s *workbuddy.Service, h *fakeHostHarness, authIndex string, refresh bool) workbuddy.AccountModelsResponse {
	t.Helper()
	q := url.Values{"auth_index": {authIndex}}
	if refresh {
		q.Set("refresh", "1")
	}
	res, err := s.HandleManagement(context.Background(), "audit-panel", h.call, http.MethodGet, "/v0/management/plugins/cpa-workbuddy/models", q, nil, "0.2.3")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("model list failed: status=%d err=%v body=%s", res.StatusCode, err, res.Body)
	}
	var out workbuddy.AccountModelsResponse
	if err := json.Unmarshal(res.Body, &out); err != nil {
		t.Fatalf("invalid model list response: %v body=%s", err, res.Body)
	}
	return out
}

func auditAuthJSON(t *testing.T, h *fakeHostHarness, authIndex string) map[string]any {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	raw, err := json.Marshal(h.authMap[authIndex]["json"])
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func auditJSONBody(t *testing.T, data any) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"code": 0, "data": data})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestAuditH1QuotaTimeoutPersistsRotatedRefreshToken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := workbuddy.New()
		defer s.Close()
		auth := namedCredential(t, s, map[string]any{
			"site": "workbuddy", "uid": "timeout-user", "access_token": "access-1", "refresh_token": "refresh-1",
			"expires_at":         time.Now().Add(time.Minute).UTC().Format(time.RFC3339),
			"refresh_expires_at": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339),
		}, "workbuddy-a.json")
		h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
		h.handler = func(method, reqURL string, body []byte) (int, []byte) {
			if strings.HasSuffix(reqURL, "/v2/plugin/auth/token/refresh") {
				time.Sleep(16 * time.Second)
				return 200, []byte(`{"code":0,"data":{"accessToken":"access-2","refreshToken":"refresh-2","expiresIn":3600,"refreshExpiresIn":7200}}`)
			}
			return 404, []byte(`{}`)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, _ = invoke(s, ctx, "quota.fetch", map[string]any{"auth_index": "workbuddy-a", "host_callback_id": "h1-timeout"}, h.call)
		stored := auditAuthJSON(t, h, "workbuddy-a")
		if stored["refresh_token"] != "refresh-2" || stored["access_token"] != "access-2" {
			t.Fatalf("rotated token after quota timeout was not stored: %+v", stored)
		}
	})
}

func TestAuditH1PanelSaveFailureDoesNotDiscardRotation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := workbuddy.New()
		defer s.Close()
		auth := namedCredential(t, s, map[string]any{
			"site": "workbuddy", "uid": "save-fail-user", "access_token": "access-1", "refresh_token": "refresh-1",
			"expires_at":         time.Now().Add(time.Minute).UTC().Format(time.RFC3339),
			"refresh_expires_at": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339),
		}, "workbuddy-a.json")
		h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
		var mu sync.Mutex
		failing := true
		refreshes := 0
		h.callOverride = func(method string) ([]byte, error, bool) {
			if method != "host.auth.save" {
				return nil, nil, false
			}
			mu.Lock()
			defer mu.Unlock()
			if failing {
				return nil, errors.New("isolated save failure"), true
			}
			return nil, nil, false
		}
		h.handler = func(method, reqURL string, body []byte) (int, []byte) {
			switch {
			case strings.HasSuffix(reqURL, "/v2/plugin/auth/token/refresh"):
				mu.Lock()
				refreshes++
				n := refreshes
				mu.Unlock()
				refresh := "refresh-2"
				if n > 1 {
					refresh = "refresh-3"
				}
				return 200, []byte(`{"code":0,"data":{"accessToken":"access-2","refreshToken":"` + refresh + `","expiresIn":3600,"refreshExpiresIn":7200}}`)
			case strings.HasSuffix(reqURL, "/v3/config"):
				return 200, []byte(`{"code":0,"data":{"agents":[{"name":"cli","models":["hy4flash"]}],"models":[{"id":"hy4flash","credits":"x0.00"}]}}`)
			}
			return 404, []byte(`{}`)
		}
		auditPanelRefreshAuth(t, s, h, "workbuddy-a", true)
		time.Sleep(2 * time.Minute)
		mu.Lock()
		failing = false
		mu.Unlock()
		auditPanelRefreshAuth(t, s, h, "workbuddy-a", true)
		mu.Lock()
		refreshCount := refreshes
		mu.Unlock()
		stored := auditAuthJSON(t, h, "workbuddy-a")
		if refreshCount != 1 {
			t.Fatalf("upstream refresh count = %d, want cached rotation reused once after >1m save outage", refreshCount)
		}
		if stored["refresh_token"] != "refresh-2" || stored["access_token"] != "access-2" {
			t.Fatalf("rotation was not retried into storage: %+v", stored)
		}
	})
}
func TestAuditH2PanelRefreshKeepsHostRotationAndSettings(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	auth := parsedIdentity(t, "workbuddy", "")
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	h.handler = func(method, reqURL string, body []byte) (int, []byte) {
		if strings.HasSuffix(reqURL, "/v3/config") {
			h.mu.Lock()
			fields := h.authMap["workbuddy-a"]["json"].(map[string]any)
			fields["access_token"] = "access-2"
			fields["refresh_token"] = "refresh-2"
			fields["disabled"] = true
			fields["priority"] = float64(9)
			h.mu.Unlock()
			return 200, []byte(`{"code":0,"data":{"agents":[{"name":"cli","models":["hy4flash"]}],"models":[{"id":"hy4flash","credits":"x0.00"}]}}`)
		}
		return 404, []byte(`{}`)
	}
	out := auditPanelRefreshAuth(t, s, h, "workbuddy-a", true)
	if len(out.Models) != 1 {
		t.Fatalf("models = %+v", out.Models)
	}
	stored := auditAuthJSON(t, h, "workbuddy-a")
	if stored["access_token"] != "access-2" || stored["refresh_token"] != "refresh-2" || stored["disabled"] != true || stored["priority"] != float64(9) {
		t.Fatalf("panel refresh overwrote host changes: %+v", stored)
	}
	if stored["model_snapshot"] == nil {
		t.Fatalf("panel refresh did not persist snapshot: %+v", stored)
	}
}

func TestAuditH2QuotaSaveKeepsConcurrentSettings(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	auth := namedCredential(t, s, map[string]any{
		"site": "workbuddy", "uid": "quota-user", "access_token": "access-1", "refresh_token": "refresh-1",
		"expires_at":         time.Now().Add(time.Minute).UTC().Format(time.RFC3339),
		"refresh_expires_at": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339),
	}, "workbuddy-a.json")
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	h.handler = func(method, reqURL string, body []byte) (int, []byte) {
		switch {
		case strings.HasSuffix(reqURL, "/v2/plugin/auth/token/refresh"):
			h.mu.Lock()
			fields := h.authMap["workbuddy-a"]["json"].(map[string]any)
			fields["disabled"] = true
			fields["priority"] = float64(9)
			h.mu.Unlock()
			return 200, []byte(`{"code":0,"data":{"accessToken":"access-2","refreshToken":"refresh-2","expiresIn":3600,"refreshExpiresIn":7200}}`)
		case strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-summary"):
			return 200, []byte(`{"code":0,"data":{"IsPaidUser":false,"CreditGroups":[{"Kind":"plan_base","CycleTotalCapacity":"500","CycleUsedCapacity":"100","CycleRemainCapacity":"400"}]}}`)
		case strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-paid-packages"), strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-free-packages"):
			return 200, []byte(`{"code":0,"data":{"Accounts":[],"TotalCount":0}}`)
		}
		return 404, []byte(`{}`)
	}
	if _, err := invoke(s, context.Background(), "quota.fetch", map[string]any{"auth_index": "workbuddy-a", "host_callback_id": "h2-quota"}, h.call); err != nil {
		t.Fatal(err)
	}
	stored := auditAuthJSON(t, h, "workbuddy-a")
	if stored["access_token"] != "access-2" || stored["refresh_token"] != "refresh-2" || stored["disabled"] != true || stored["priority"] != float64(9) {
		t.Fatalf("quota save overwrote concurrent settings: %+v", stored)
	}
}

func TestAuditH3HtmlCatalogKeepsSnapshotAndFreeGuard(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := workbuddy.New()
		defer s.Close()
		if err := s.Reconfigure([]byte("block_paid_after_free: true\nsmart_model_aggregation: true\n")); err != nil {
			t.Fatal(err)
		}
		auth := parsedIdentity(t, "workbuddy", "")
		h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
		catalog := freeGuardCatalogBoth
		h.handler = func(method, reqURL string, body []byte) (int, []byte) {
			if strings.HasSuffix(reqURL, "/v3/config") {
				if catalog == "html" {
					return 403, []byte("<html>temporary challenge</html>")
				}
				return 200, []byte(`{"code":0,"data":` + catalog + `}`)
			}
			return 404, []byte(`{}`)
		}
		freeGuardPanelRefresh(t, s, h)
		hostAuth := freeGuardHostAuth(t, s, h, "workbuddy-a")
		catalog = "html"
		got, err := invoke(s, context.Background(), "model.for_auth", map[string]any{
			"AuthID": hostAuth.ID, "AuthProvider": hostAuth.Provider, "StorageJSON": hostAuth.StorageJSON,
			"Metadata": hostAuth.Metadata, "host_callback_id": "h3-html",
		}, h.call)
		if err != nil {
			t.Fatal(err)
		}
		resp := got.(workbuddy.ModelResponse)
		if len(resp.Models) != 1 || !strings.Contains(resp.Models[0].ID, "hy4flash") {
			t.Fatalf("HTML catalog discarded last good model list: %+v", resp.Models)
		}
		// A paid-only catalog after the HTML glitch must still be blocked.
		catalog = freeGuardCatalogPaidOnly
		latest := freeGuardPanelRefresh(t, s, h)
		upstream := 0
		_, err = invoke(s, context.Background(), "executor.execute", requestProtocolInput(latest, "wb/hy4flash", guardChatPayload()), guardExecuteCall(h, &upstream))
		if err == nil || upstream != 0 {
			t.Fatalf("HTML catalog disabled paid guard: err=%v upstream=%d", err, upstream)
		}
	})
}

func TestAuditH4ImportAndRenewalClearStaleRefreshExpiry(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	auth := refreshIdentity(t, "workbuddy", "", 3*time.Minute)
	h := newRotationHost(t, auth)
	h.onRefresh = func(req httpRequest) ([]byte, error) {
		return success(map[string]any{"accessToken": "access-next", "refreshToken": "refresh-next", "expiresIn": 3600})
	}
	got, err := invoke(s, context.Background(), "auth.refresh", refreshWire(auth), h.call)
	if err != nil {
		t.Fatal(err)
	}
	refreshed := got.(workbuddy.RefreshResponse).Auth
	if value := refreshed.Metadata["refresh_expires_at"]; value != nil && value != "" {
		t.Fatalf("renewal kept stale refresh expiry %v", value)
	}
}

func TestAuditH5SubdirectorySaveDoesNotOverwriteRootAccount(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	root := namedCredential(t, s, map[string]any{
		"site": "workbuddy", "uid": "root-user", "access_token": "root-access", "refresh_token": "root-refresh",
		"expires_at": "2030-01-01T00:00:00Z",
	}, "account.json")
	nested := namedCredential(t, s, map[string]any{
		"site": "workbuddy", "uid": "nested-user", "access_token": "nested-access", "refresh_token": "nested-refresh",
		"expires_at":         time.Now().Add(time.Minute).UTC().Format(time.RFC3339),
		"refresh_expires_at": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339),
	}, "team/account.json")
	h := newFakeHostHarness(t, []workbuddy.AuthData{root, nested})
	h.authMap["workbuddy-a"]["name"] = "account.json"
	h.authMap["workbuddy-b"]["name"] = "team/account.json"
	h.files[0]["name"] = "account.json"
	h.files[1]["name"] = "team/account.json"
	h.handler = func(method, reqURL string, body []byte) (int, []byte) {
		switch {
		case strings.HasSuffix(reqURL, "/v2/plugin/auth/token/refresh"):
			return 200, []byte(`{"code":0,"data":{"accessToken":"nested-access-2","refreshToken":"nested-refresh-2","expiresIn":3600}}`)
		case strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-summary"):
			return 200, []byte(`{"code":0,"data":{"IsPaidUser":false,"CreditGroups":[{"Kind":"plan_base","CycleTotalCapacity":"500","CycleUsedCapacity":"100","CycleRemainCapacity":"400"}]}}`)
		case strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-paid-packages"), strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-free-packages"):
			return 200, []byte(`{"code":0,"data":{"Accounts":[],"TotalCount":0}}`)
		}
		return 404, []byte(`{}`)
	}
	_, _ = invoke(s, context.Background(), "quota.fetch", map[string]any{"auth_index": "workbuddy-b", "host_callback_id": "h5-subdir"}, h.call)
	rootStored := auditAuthJSON(t, h, "workbuddy-a")
	if rootStored["access_token"] != "root-access" || rootStored["refresh_token"] != "root-refresh" || rootStored["uid"] != "root-user" {
		t.Fatalf("subdirectory save overwrote root account: %+v", rootStored)
	}
	nestedStored := auditAuthJSON(t, h, "workbuddy-b")
	if nestedStored["refresh_token"] != "nested-refresh" {
		t.Fatalf("subdirectory credential was unexpectedly written: %+v", nestedStored)
	}
}

func TestAuditM2QuotaUsesHostFileNameAndRequiresName(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	rawAuth := map[string]any{
		"provider": "workbuddy", "type": "workbuddy", "credential_type": "browser", "version": 1,
		"site": "workbuddy", "uid": "relocated", "access_token": "access-1", "refresh_token": "refresh-1",
		"expires_at":         time.Now().Add(time.Minute).UTC().Format(time.RFC3339),
		"refresh_expires_at": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339),
	}
	raw, err := json.Marshal(rawAuth)
	if err != nil {
		t.Fatal(err)
	}
	auth := parseRefreshAuth(t, raw)
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	h.authMap["workbuddy-a"]["name"] = "renamed.json"
	h.authMap["workbuddy-a"]["path"] = "/tmp/renamed.json"
	h.files[0]["name"] = "renamed.json"
	h.handler = func(method, reqURL string, body []byte) (int, []byte) {
		switch {
		case strings.HasSuffix(reqURL, "/v2/plugin/auth/token/refresh"):
			return 200, []byte(`{"code":0,"data":{"accessToken":"access-2","refreshToken":"refresh-2","expiresIn":3600}}`)
		case strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-summary"):
			return 200, []byte(`{"code":0,"data":{"IsPaidUser":false,"CreditGroups":[{"Kind":"plan_base","CycleTotalCapacity":"500","CycleUsedCapacity":"100","CycleRemainCapacity":"400"}]}}`)
		case strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-paid-packages"), strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-free-packages"):
			return 200, []byte(`{"code":0,"data":{"Accounts":[],"TotalCount":0}}`)
		}
		return 404, []byte(`{}`)
	}
	if _, err := invoke(s, context.Background(), "quota.fetch", map[string]any{"auth_index": "workbuddy-a", "StorageJSON": raw, "host_callback_id": "m2-renamed"}, h.call); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	_, savedRenamed := h.saved["renamed.json"]
	extra := len(h.saved)
	v := h.calls
	h.mu.Unlock()
	if !savedRenamed || extra != 1 {
		t.Fatalf("quota save used wrong files: saved=%v calls=%v", h.saved, v)
	}

	// Without any host filename the save must fail as a warning, not silently succeed to a fabricated file.
	h2 := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	h2.authMap["workbuddy-a"]["name"] = ""
	h2.authMap["workbuddy-a"]["path"] = ""
	if fields, ok := h2.authMap["workbuddy-a"]["json"].(map[string]any); ok {
		delete(fields, "file_name")
	}
	h2.files[0]["name"] = ""
	h2.handler = h.handler
	if _, err := invoke(s, context.Background(), "quota.fetch", map[string]any{"auth_index": "workbuddy-a", "StorageJSON": raw, "host_callback_id": "m2-missing"}, h2.call); err != nil {
		t.Fatal(err)
	}
	h2.mu.Lock()
	savedCount := len(h2.saved)
	logged := slices.Contains(h2.calls, "host.log")
	h2.mu.Unlock()
	if savedCount != 0 {
		t.Fatalf("missing filename fabricated a host save: %v", h2.saved)
	}
	if !logged {
		t.Fatal("missing filename save failure was not reported as a warning")
	}
}

func TestAuditM3ReloginPreservesPaidAfterFreeBlock(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	if err := s.Reconfigure([]byte("block_paid_after_free: true\nsmart_model_aggregation: true\n")); err != nil {
		t.Fatal(err)
	}
	auth := parsedIdentity(t, "workbuddy", "")
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	h.handler = func(method, reqURL string, body []byte) (int, []byte) {
		switch {
		case strings.HasSuffix(reqURL, "/v3/config"):
			return 200, []byte(`{"code":0,"data":` + freeGuardCatalogFreeVariant + `}`)
		}
		return 404, []byte(`{}`)
	}
	freeGuardPanelRefresh(t, s, h)
	// Next catalog is paid-only; re-login must carry the prior free history.
	h.handler = func(method, reqURL string, body []byte) (int, []byte) {
		switch {
		case strings.HasSuffix(reqURL, "/v3/config"):
			return 200, []byte(`{"code":0,"data":` + freeGuardCatalogPaidOnly + `}`)
		case strings.Contains(reqURL, "/v2/plugin/auth/state"):
			return 200, auditJSONBody(t, stateReply("workbuddy"))
		case strings.Contains(reqURL, "/v2/plugin/auth/token?"):
			return 200, auditJSONBody(t, tokenReply())
		case strings.Contains(reqURL, "/v2/plugin/login/account?"):
			return 200, auditJSONBody(t, map[string]any{"uid": "person", "nickname": "Person", "type": "personal"})
		}
		return 404, []byte(`{}`)
	}
	flow := begin(t, s, "workbuddy", h.call)
	var got workbuddy.PollResponse
	for range 3 {
		out, err := invoke(s, context.Background(), "auth.login.poll", map[string]any{
			"Provider": "workbuddy", "State": flow.State, "host_callback_id": "m3-poll",
		}, h.call)
		if err != nil {
			t.Fatal(err)
		}
		got = out.(workbuddy.PollResponse)
		if got.Status == "success" {
			break
		}
	}
	if got.Status != "success" {
		t.Fatalf("relogin did not complete: %+v", got)
	}
	upstream := 0
	_, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(got.Auth, "wb/hy4flash", guardChatPayload()), guardExecuteCall(h, &upstream))
	if err == nil || upstream != 0 {
		t.Fatalf("relogin cleared paid-after-free block: err=%v upstream=%d", err, upstream)
	}
}

func TestAuditM4DisabledPeerStopsBlockingOthers(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	if err := s.Reconfigure([]byte("block_paid_after_free: true\nsmart_model_aggregation: true\n")); err != nil {
		t.Fatal(err)
	}
	authA := namedCredential(t, s, map[string]any{"site": "workbuddy", "uid": "peer-a", "access_token": "a"}, "workbuddy-a.json")
	authB := namedCredential(t, s, map[string]any{"site": "workbuddy", "uid": "peer-b", "access_token": "b"}, "workbuddy-b.json")
	h := newFakeHostHarness(t, []workbuddy.AuthData{authA, authB})
	catalog := freeGuardCatalogFreeVariant
	h.handler = func(method, reqURL string, body []byte) (int, []byte) {
		if strings.HasSuffix(reqURL, "/v3/config") {
			return 200, []byte(`{"code":0,"data":` + catalog + `}`)
		}
		return 404, []byte(`{}`)
	}
	// Peer B observed the model as free and then as paid.
	auditPanelRefreshAuth(t, s, h, "workbuddy-b", true)
	catalog = freeGuardCatalogPaidOnly
	auditPanelRefreshAuth(t, s, h, "workbuddy-b", true)
	authNow := freeGuardHostAuth(t, s, h, "workbuddy-a")
	upstream := 0
	_, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(authNow, "wb/hy4flash", guardChatPayload()), guardExecuteCall(h, &upstream))
	if err == nil || upstream != 0 {
		t.Fatalf("enabled peer did not block: err=%v upstream=%d", err, upstream)
	}
	// Disable B in the host list; A should no longer be blocked by B.
	h.mu.Lock()
	h.files[1]["disabled"] = true
	h.mu.Unlock()
	upstream = 0
	if _, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(authNow, "wb/hy4flash", guardChatPayload()), guardExecuteCall(h, &upstream)); err != nil {
		t.Fatalf("disabled peer still blocked request: %v", err)
	}
	if upstream != 1 {
		t.Fatalf("upstream requests after disabling peer = %d, want 1", upstream)
	}
}

func TestAuditM5AndOps13UnprefixedAndAggregatedModelIDs(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	auth := parsedIdentity(t, "workbuddy-ai", "")
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	h.handler = func(method, reqURL string, body []byte) (int, []byte) {
		if strings.HasSuffix(reqURL, "/v3/config") {
			return 200, []byte(`{"code":0,"data":{"agents":[{"name":"cli","models":["hy4flash-free"]}],"models":[{"id":"hy4flash-free","name":"HY4 Flash","credits":"x0.00"}]}}`)
		}
		return 404, []byte(`{}`)
	}
	models := auditPanelRefreshAuth(t, s, h, "workbuddy-ai-a", true)
	if len(models.Models) != 1 || models.Models[0].ID != "hy4flash" || models.Prefix != "wb-ai/" {
		t.Fatalf("panel model IDs = %+v prefix=%q", models.Models, models.Prefix)
	}
	hostAuth := freeGuardHostAuth(t, s, h, "workbuddy-ai-a")
	// Both the registered aggregated ID and the raw unprefixed ID must route.
	for _, model := range []string{"wb-ai/hy4flash", "hy4flash"} {
		var observed httpRequest
		call := requestProtocolHost(t, func(req httpRequest) { observed = req })
		if _, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(hostAuth, model, guardChatPayload()), call); err != nil {
			t.Fatalf("model %s rejected: %v", model, err)
		}
		body := requestProtocolBody(t, observed)
		if string(body["model"]) != `"hy4flash-free"` {
			t.Fatalf("model %s upstream body = %s", model, body["model"])
		}
	}
}

func TestAuditM5ReadmePrefixOffUsesRawIDs(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	if err := s.Reconfigure([]byte("cn_model_prefix: false\nsmart_model_aggregation: true\n")); err != nil {
		t.Fatal(err)
	}
	auth := parsedIdentity(t, "workbuddy", "")
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	h.handler = func(method, reqURL string, body []byte) (int, []byte) {
		if strings.HasSuffix(reqURL, "/v3/config") {
			return 200, []byte(`{"code":0,"data":` + freeGuardCatalogFreeVariant + `}`)
		}
		return 404, []byte(`{}`)
	}
	models := auditPanelRefreshAuth(t, s, h, "workbuddy-a", true)
	if len(models.Models) != 1 || models.Models[0].ID != "hy4flash" || models.Prefix != "" {
		t.Fatalf("prefix-off model list = %+v prefix=%q", models.Models, models.Prefix)
	}
}

func TestAuditM6AggregationUsesRoutedVariantDetailsAndKeepsCustomIDs(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	auth := parsedIdentity(t, "workbuddy", "")
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	catalog := `{"agents":[{"name":"cli","models":["hy4flash-free","hy4flash-hk","custom:gpt-us","custom:gpt-eu"]}],"models":[` +
		`{"id":"hy4flash-free","name":"Free Variant","maxInputTokens":1000000,"supportsImages":true,"credits":"x0.00"},` +
		`{"id":"hy4flash-hk","name":"Paid Variant","maxInputTokens":32000,"credits":"x1.20"},` +
		`{"id":"custom:gpt-us","name":"US","credits":"x0.00"},` +
		`{"id":"custom:gpt-eu","name":"EU","credits":"x1.00"}]}`
	h.handler = func(method, reqURL string, body []byte) (int, []byte) {
		if strings.HasSuffix(reqURL, "/v3/config") {
			return 200, []byte(`{"code":0,"data":` + catalog + `}`)
		}
		return 404, []byte(`{}`)
	}
	models := auditPanelRefreshAuth(t, s, h, "workbuddy-a", true)
	byID := map[string]workbuddy.CatalogModel{}
	for _, m := range models.Models {
		byID[m.ID] = m
	}
	if len(byID) != 3 {
		t.Fatalf("aggregated models = %+v", models.Models)
	}
	flash, ok := byID["hy4flash"]
	if !ok || flash.ContextLength != 1000000 || !flash.Images {
		t.Fatalf("aggregated details did not follow routed free variant: %+v", flash)
	}
	if _, ok := byID["custom:gpt-us"]; !ok {
		t.Fatalf("custom model ID was stripped: %+v", models.Models)
	}
	if _, ok := byID["custom:gpt-eu"]; !ok {
		t.Fatalf("custom model ID was merged: %+v", models.Models)
	}
	hostAuth := freeGuardHostAuth(t, s, h, "workbuddy-a")
	var observed httpRequest
	call := requestProtocolHost(t, func(req httpRequest) { observed = req })
	if _, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(hostAuth, "wb/hy4flash", guardChatPayload()), call); err != nil {
		t.Fatal(err)
	}
	body := requestProtocolBody(t, observed)
	if string(body["model"]) != `"hy4flash-free"` {
		t.Fatalf("aggregated model routed to wrong variant: %s", body["model"])
	}
}

func TestAuditM8CancellationCancelsHostHTTPOperation(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	auth := parsedIdentity(t, "workbuddy", "")
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	entered := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	var cancels []map[string]any
	h.callOverride = func(method string) ([]byte, error, bool) {
		switch method {
		case "host.http.operation_open":
			return []byte(`{"ok":true,"result":{"operation_id":"op-1"}}`), nil, true
		case "host.http.cancel":
			return []byte(`{"ok":true,"result":{}}`), nil, true
		}
		return nil, nil, false
	}
	h.handler = func(method, reqURL string, body []byte) (int, []byte) {
		if strings.HasSuffix(reqURL, "/v3/config") {
			close(entered)
			<-release
			return 200, []byte(`{"code":0,"data":{"agents":[]}}`)
		}
		return 404, []byte(`{}`)
	}
	call := func(method string, raw []byte) ([]byte, error) {
		if method == "host.http.cancel" {
			var req map[string]any
			if err := json.Unmarshal(raw, &req); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			cancels = append(cancels, req)
			mu.Unlock()
		}
		return h.call(method, raw)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := invoke(s, ctx, "model.for_auth", map[string]any{
			"AuthID": auth.ID, "AuthProvider": auth.Provider, "StorageJSON": auth.StorageJSON,
			"Metadata": auth.Metadata, "host_callback_id": "m8-cancel",
		}, call)
		done <- err
	}()
	<-entered
	cancel()
	deadline := time.After(2 * time.Second)
	for {
		mu.Lock()
		n := len(cancels)
		mu.Unlock()
		if n > 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("cancellation did not call host.http.cancel")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	close(release)
	<-done
	mu.Lock()
	defer mu.Unlock()
	if len(cancels) != 1 || cancels[0]["operation_id"] != "op-1" || cancels[0]["host_callback_id"] != "m8-cancel" {
		t.Fatalf("cancel request = %+v", cancels)
	}
}

func TestAuditOps1CatalogFreeFlagOverridesFreeName(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	auth := parsedIdentity(t, "workbuddy", "")
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	catalog := `{"agents":[{"name":"cli","models":["hy4flash-free","hy4flash-hk"]}],"models":[` +
		`{"id":"hy4flash-free","name":"Free Flash","credits":"x1.20"},` +
		`{"id":"hy4flash-hk","name":"HK Flash","credits":"x0.00"}]}`
	h.handler = func(method, reqURL string, body []byte) (int, []byte) {
		if strings.HasSuffix(reqURL, "/v3/config") {
			return 200, []byte(`{"code":0,"data":` + catalog + `}`)
		}
		return 404, []byte(`{}`)
	}
	models := auditPanelRefreshAuth(t, s, h, "workbuddy-a", true)
	if len(models.Models) != 1 || models.Models[0].ID != "hy4flash" || models.Models[0].Free == nil || !*models.Models[0].Free || models.Models[0].CreditRate == nil || *models.Models[0].CreditRate != 0 {
		t.Fatalf("free variant selection = %+v", models.Models)
	}
	hostAuth := freeGuardHostAuth(t, s, h, "workbuddy-a")
	var observed httpRequest
	call := requestProtocolHost(t, func(req httpRequest) { observed = req })
	if _, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(hostAuth, "wb/hy4flash", guardChatPayload()), call); err != nil {
		t.Fatal(err)
	}
	body := requestProtocolBody(t, observed)
	if string(body["model"]) != `"hy4flash-hk"` {
		t.Fatalf("request routed to paid-looking variant: %s", body["model"])
	}
}

func TestAuditOps2bEnablingGuardSeedsHistoryFromSnapshot(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	auth := parsedIdentity(t, "workbuddy", "")
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	catalog := freeGuardCatalogFreeVariant
	h.handler = func(method, reqURL string, body []byte) (int, []byte) {
		if strings.HasSuffix(reqURL, "/v3/config") {
			return 200, []byte(`{"code":0,"data":` + catalog + `}`)
		}
		return 404, []byte(`{}`)
	}
	freeGuardPanelRefresh(t, s, h)
	if err := s.Reconfigure([]byte("block_paid_after_free: true\nsmart_model_aggregation: true\n")); err != nil {
		t.Fatal(err)
	}
	catalog = freeGuardCatalogPaidOnly
	latest := freeGuardPanelRefresh(t, s, h)
	upstream := 0
	_, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(latest, "wb/hy4flash", guardChatPayload()), guardExecuteCall(h, &upstream))
	if err == nil || upstream != 0 {
		t.Fatalf("enabling guard did not seed history from prior snapshot: err=%v upstream=%d", err, upstream)
	}
}

func TestAuditOps18PanelRefreshRenewsOnUpstream401(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	auth := refreshIdentity(t, "workbuddy", "", time.Hour)
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	var mu sync.Mutex
	configCalls, refreshes := 0, 0
	h.handler = func(method, reqURL string, body []byte) (int, []byte) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasSuffix(reqURL, "/v2/plugin/auth/token/refresh"):
			refreshes++
			return 200, []byte(`{"code":0,"data":{"accessToken":"access-2","refreshToken":"refresh-2","expiresIn":3600}}`)
		case strings.HasSuffix(reqURL, "/v3/config"):
			configCalls++
			if configCalls == 1 {
				return 401, []byte(`{"code":401,"message":"expired"}`)
			}
			return 200, []byte(`{"code":0,"data":{"agents":[{"name":"cli","models":["hy4flash"]}],"models":[{"id":"hy4flash","credits":"x0.00"}]}}`)
		}
		return 404, []byte(`{}`)
	}
	models := auditPanelRefreshAuth(t, s, h, "workbuddy-a", true)
	if len(models.Models) != 1 || models.Models[0].ID != "hy4flash" {
		t.Fatalf("panel models after 401 = %+v", models.Models)
	}
	mu.Lock()
	defer mu.Unlock()
	if refreshes != 1 || configCalls < 2 {
		t.Fatalf("401 did not renew and retry: refreshes=%d configCalls=%d", refreshes, configCalls)
	}
}

func TestAuditL4LoginAccountListFailureKeepsSession(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	call := host(t, func(req httpRequest) ([]byte, error) {
		u, _ := url.Parse(req.URL)
		switch u.Path {
		case "/v2/plugin/auth/state":
			return success(stateReply("workbuddy"))
		case "/v2/plugin/auth/token":
			return success(tokenReply())
		case "/v2/plugin/login/account":
			return success(map[string]any{"uid": "person", "nickname": "Person", "type": "personal"})
		}
		return nil, errors.New("unexpected login request")
	})
	flow := begin(t, s, "workbuddy", call)
	failing := true
	pollCall := func(method string, raw []byte) ([]byte, error) {
		if method == "host.auth.list" && failing {
			failing = false
			return nil, errors.New("host list unavailable")
		}
		return call(method, raw)
	}
	if _, err := invoke(s, context.Background(), "auth.login.poll", map[string]any{
		"Provider": "workbuddy", "State": flow.State, "host_callback_id": "l4-first",
	}, pollCall); err == nil {
		t.Fatal("first poll did not report host auth list failure")
	}
	out, err := invoke(s, context.Background(), "auth.login.poll", map[string]any{
		"Provider": "workbuddy", "State": flow.State, "host_callback_id": "l4-second",
	}, call)
	if err != nil {
		t.Fatal(err)
	}
	if got := out.(workbuddy.PollResponse); got.Status != "success" || got.Auth.ID == "" {
		t.Fatalf("session was lost after account list failure: %+v", got)
	}
}

func TestAuditL5TransientLoginFailuresKeepSession(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	tokens := 0
	call := host(t, func(req httpRequest) ([]byte, error) {
		u, _ := url.Parse(req.URL)
		switch u.Path {
		case "/v2/plugin/auth/state":
			return success(stateReply("workbuddy"))
		case "/v2/plugin/auth/token":
			tokens++
			switch tokens {
			case 1:
				return response(502, map[string]any{"message": "gateway"})
			case 2:
				return nil, errors.New("network unavailable")
			default:
				return success(tokenReply())
			}
		case "/v2/plugin/login/account":
			return success(map[string]any{"uid": "person", "nickname": "Person", "type": "personal"})
		}
		return nil, errors.New("unexpected login request")
	})
	flow := begin(t, s, "workbuddy", call)
	for i, want := range []string{"pending", "pending", "success"} {
		out, err := invoke(s, context.Background(), "auth.login.poll", map[string]any{
			"Provider": "workbuddy", "State": flow.State, "host_callback_id": "l5-poll",
		}, call)
		if err != nil {
			t.Fatalf("poll %d error: %v", i, err)
		}
		if got := out.(workbuddy.PollResponse); got.Status != want {
			t.Fatalf("poll %d status = %q, want %q (%+v)", i, got.Status, want, got)
		}
	}
}

func TestAuditH1LogFailureKeepsRotatedAuthUpdate(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	auth := namedCredential(t, s, map[string]any{
		"site": "workbuddy", "uid": "log-fail-user", "access_token": "access-1", "refresh_token": "refresh-1",
		"expires_at":         time.Now().Add(time.Minute).UTC().Format(time.RFC3339),
		"refresh_expires_at": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339),
	}, "workbuddy-a.json")
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	h.handler = func(method, reqURL string, body []byte) (int, []byte) {
		switch {
		case strings.HasSuffix(reqURL, "/v2/plugin/auth/token/refresh"):
			return 200, []byte(`{"code":0,"data":{"accessToken":"access-2","refreshToken":"refresh-2","expiresIn":3600}}`)
		case strings.HasSuffix(reqURL, "/v3/config"):
			return 200, []byte(`{"code":0,"data":{"agents":[{"name":"cli","models":["hy4flash"]}],"models":[{"id":"hy4flash","credits":"x0.00"}]}}`)
		}
		return 404, []byte(`{}`)
	}
	call := func(method string, raw []byte) ([]byte, error) {
		if method == "host.log" {
			return nil, errors.New("diagnostic sink unavailable")
		}
		return h.call(method, raw)
	}
	out, err := invoke(s, context.Background(), "model.for_auth", map[string]any{
		"AuthID": auth.ID, "AuthProvider": auth.Provider, "StorageJSON": auth.StorageJSON,
		"Metadata": auth.Metadata, "host_callback_id": "h1-log",
	}, call)
	if err != nil {
		t.Fatal(err)
	}
	got := out.(workbuddy.ModelResponse)
	if got.AuthUpdate.ID != auth.ID || got.AuthUpdate.Metadata["refresh_token"] != "refresh-2" || got.AuthUpdate.Metadata["access_token"] != "access-2" {
		t.Fatalf("log failure discarded rotated AuthUpdate: %+v", got.AuthUpdate)
	}
}

func TestAuditOps2cPanelFailedLoadKeepsGuardEntry(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	if err := s.Reconfigure([]byte("block_paid_after_free: true\nsmart_model_aggregation: true\n")); err != nil {
		t.Fatal(err)
	}
	authA := namedCredential(t, s, map[string]any{"site": "workbuddy", "uid": "guard-a", "access_token": "a"}, "workbuddy-a.json")
	authB := namedCredential(t, s, map[string]any{"site": "workbuddy", "uid": "guard-b", "access_token": "b"}, "workbuddy-b.json")
	h := newFakeHostHarness(t, []workbuddy.AuthData{authB, authA})
	h.authMap["workbuddy-a"]["name"] = "workbuddy-a.json"
	h.authMap["workbuddy-b"]["name"] = "workbuddy-b.json"
	catalog := freeGuardCatalogFreeVariant
	h.handler = func(method, reqURL string, body []byte) (int, []byte) {
		if strings.HasSuffix(reqURL, "/v3/config") {
			return 200, []byte(`{"code":0,"data":` + catalog + `}`)
		}
		return 404, []byte(`{}`)
	}
	// Find A's actual auth index in the fake host.
	h.mu.Lock()
	indexA, indexB := "", ""
	for idx, rec := range h.authMap {
		fields, _ := rec["json"].(map[string]any)
		switch fields["uid"] {
		case "guard-a":
			indexA = idx
		case "guard-b":
			indexB = idx
		}
	}
	h.mu.Unlock()
	auditPanelRefreshAuth(t, s, h, indexA, true)
	catalog = freeGuardCatalogPaidOnly
	auditPanelRefreshAuth(t, s, h, indexA, true)
	authNow := freeGuardHostAuth(t, s, h, indexB)
	upstream := 0
	_, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(authNow, "wb/hy4flash", guardChatPayload()), guardExecuteCall(h, &upstream))
	if err == nil || upstream != 0 {
		t.Fatalf("guard history missing before panel load: err=%v upstream=%d", err, upstream)
	}
	// Dashboard load fails to read A; its previous guard entry must survive.
	call := func(method string, raw []byte) ([]byte, error) {
		if method == "host.auth.get" && strings.Contains(string(raw), indexA) {
			return []byte(`{"ok":false,"error":{"code":"unavailable","message":"host read failed"}}`), nil
		}
		return h.call(method, raw)
	}
	res, err := s.HandleManagement(context.Background(), "ops2c-dashboard", call, http.MethodGet, "/v0/management/plugins/cpa-workbuddy/dashboard", nil, nil, "0.2.3")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("dashboard failed: status=%d err=%v", res.StatusCode, err)
	}
	upstream = 0
	_, err = invoke(s, context.Background(), "executor.execute", requestProtocolInput(authNow, "wb/hy4flash", guardChatPayload()), guardExecuteCall(h, &upstream))
	if err == nil || upstream != 0 {
		t.Fatalf("failed panel load dropped guard entry: err=%v upstream=%d", err, upstream)
	}
}
