package workbuddy_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"cpa-workbuddy/internal/workbuddy"
)

// A token rotated upstream must survive any failure or cancellation of the
// follow-up model discovery: model.for_auth still succeeds with AuthUpdate and
// keeps exposing the last good model list so CPA does not unregister it.
func TestAudit3ModelDiscoveryAfterRotationReturnsRenewedAuthAndSnapshot(t *testing.T) {
	for _, reactive := range []bool{false, true} {
		name := "proactive"
		if reactive {
			name = "reactive-401"
		}
		t.Run(name, func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			auth := guardTestAuth(t, "workbuddy", "rotation-user", nil)
			rawMap := map[string]any{}
			if err := json.Unmarshal(auth.StorageJSON, &rawMap); err != nil {
				t.Fatal(err)
			}
			rawMap["access_token"] = "access-1"
			rawMap["refresh_token"] = "refresh-1"
			rawMap["refresh_expires_at"] = time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339Nano)
			rawBytes, err := json.Marshal(rawMap)
			if err != nil {
				t.Fatal(err)
			}
			auth = parseRefreshAuth(t, rawBytes)

			var mu sync.Mutex
			failDiscovery := false
			refreshes := 0
			entered := make(chan struct{})
			release := make(chan struct{})
			closeEntered := sync.Once{}
			call := func(method string, raw []byte) ([]byte, error) {
				if method == "host.log" {
					return []byte(`{"ok":true,"result":{}}`), nil
				}
				if method == "host.http.operation_open" {
					return nil, errors.New("unsupported")
				}
				if method != "host.http.do" {
					return nil, errors.New("unexpected callback: " + method)
				}
				var req httpRequest
				if err := json.Unmarshal(raw, &req); err != nil {
					return nil, err
				}
				switch {
				case strings.HasSuffix(req.URL, "/v2/plugin/auth/token/refresh"):
					mu.Lock()
					refreshes++
					mu.Unlock()
					return success(map[string]any{"accessToken": "access-2", "refreshToken": "refresh-2", "expiresIn": 3600, "refreshExpiresIn": 7200})
				case strings.HasSuffix(req.URL, "/v3/config"):
					mu.Lock()
					failing := failDiscovery
					mu.Unlock()
					if !failing {
						return success(json.RawMessage(`{"agents":[{"name":"cli","models":["hy4flash","hy4flash-sg"]}],"models":[{"id":"hy4flash"},{"id":"hy4flash-sg"}]}`))
					}
					if reactive && strings.Join(req.Headers["Authorization"], "") == "Bearer access-1" {
						return response(401, map[string]any{"error": "unauthorized"})
					}
					closeEntered.Do(func() { close(entered) })
					<-release
					return nil, errors.New("config interrupted")
				default:
					return nil, errors.New("unexpected endpoint")
				}
			}

			// Populate a last good snapshot first.
			first, err := invoke(s, context.Background(), "model.for_auth", map[string]any{
				"AuthID": auth.ID, "AuthProvider": auth.Provider, "StorageJSON": auth.StorageJSON,
				"Metadata": auth.Metadata,
			}, call)
			if err != nil {
				t.Fatal(err)
			}
			auth = first.(workbuddy.ModelResponse).AuthUpdate
			if !reactive {
				metaRaw, err := json.Marshal(auth.Metadata)
				if err != nil {
					t.Fatal(err)
				}
				var updated map[string]any
				if err := json.Unmarshal(metaRaw, &updated); err != nil {
					t.Fatal(err)
				}
				updated["expires_at"] = time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)
				rawBytes, err = json.Marshal(updated)
				if err != nil {
					t.Fatal(err)
				}
				auth = parseRefreshAuth(t, rawBytes)
			}
			mu.Lock()
			failDiscovery = true
			mu.Unlock()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct {
				value any
				err   error
			}, 1)
			go func() {
				value, err := invoke(s, ctx, "model.for_auth", map[string]any{
					"AuthID": auth.ID, "AuthProvider": auth.Provider, "StorageJSON": auth.StorageJSON,
					"Metadata": auth.Metadata,
				}, call)
				done <- struct {
					value any
					err   error
				}{value, err}
			}()
			<-entered
			cancel()
			close(release)
			got := <-done
			if got.err != nil {
				mu.Lock()
				r := refreshes
				mu.Unlock()
				t.Fatalf("post-rotation discovery failure discarded rotated token: %v (refreshes=%d)", got.err, r)
			}
			resp := got.value.(workbuddy.ModelResponse)
			if resp.AuthUpdate.Metadata["access_token"] != "access-2" || resp.AuthUpdate.Metadata["refresh_token"] != "refresh-2" {
				t.Fatalf("AuthUpdate = %+v, want rotated tokens", resp.AuthUpdate.Metadata)
			}
			if len(resp.Models) != 1 || resp.Models[0].ID != "wb/hy4flash" {
				t.Fatalf("models after cancelled discovery = %+v, want last good wb/hy4flash", resp.Models)
			}
			mu.Lock()
			defer mu.Unlock()
			if refreshes != 1 {
				t.Fatalf("upstream refresh calls = %d, want 1", refreshes)
			}
		})
	}
}

// A rotation already cached by a save-retry path must also reach CPA when
// model.for_auth uses it and the following discovery is cancelled.
func TestAudit3CachedRotationDiscoveryCancelKeepsAuthUpdate(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	auth := guardTestAuth(t, "workbuddy", "cached-rotation", nil)
	rawMap := map[string]any{}
	if err := json.Unmarshal(auth.StorageJSON, &rawMap); err != nil {
		t.Fatal(err)
	}
	rawMap["access_token"] = "access-1"
	rawMap["refresh_token"] = "refresh-1"
	rawMap["expires_at"] = time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)
	rawMap["refresh_expires_at"] = time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339Nano)
	rawBytes, err := json.Marshal(rawMap)
	if err != nil {
		t.Fatal(err)
	}
	auth = parseRefreshAuth(t, rawBytes)
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	h.callOverride = func(method string) ([]byte, error, bool) {
		if method == "host.auth.save" {
			return nil, errors.New("isolated save failure"), true
		}
		return nil, nil, false
	}
	var mu sync.Mutex
	refreshes := 0
	h.handler = func(method, reqURL string, body []byte) (int, []byte) {
		switch {
		case strings.HasSuffix(reqURL, "/v2/plugin/auth/token/refresh"):
			mu.Lock()
			refreshes++
			mu.Unlock()
			return 200, []byte(`{"code":0,"data":{"accessToken":"access-2","refreshToken":"refresh-2","expiresIn":3600,"refreshExpiresIn":7200}}`)
		case strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-summary"):
			return 200, []byte(`{"code":0,"data":{"IsPaidUser":false,"CreditGroups":[{"Kind":"plan_base","CycleTotalCapacity":"500","CycleUsedCapacity":"100","CycleRemainCapacity":"400"}]}}`)
		case strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-paid-packages"), strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-free-packages"):
			return 200, []byte(`{"code":0,"data":{"Accounts":[],"TotalCount":0}}`)
		case strings.HasSuffix(reqURL, "/v3/config"):
			return 200, []byte(`{"code":0,"data":{"agents":[{"name":"cli","models":["hy4flash"]}],"models":[{"id":"hy4flash"}]}}`)
		}
		return 404, []byte(`{}`)
	}
	if _, err := invoke(s, context.Background(), "quota.fetch", map[string]any{
		"auth_index": "workbuddy-a", "host_callback_id": "cache-rotation",
	}, h.call); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	closeEntered := sync.Once{}
	call := func(method string, raw []byte) ([]byte, error) {
		if method == "host.http.do" {
			var req httpRequest
			if err := json.Unmarshal(raw, &req); err == nil && strings.HasSuffix(req.URL, "/v3/config") {
				closeEntered.Do(func() { close(entered) })
				<-release
				return nil, errors.New("config interrupted")
			}
		}
		return h.call(method, raw)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct {
		value any
		err   error
	}, 1)
	go func() {
		value, err := invoke(s, ctx, "model.for_auth", map[string]any{
			"AuthID": auth.ID, "AuthProvider": auth.Provider, "StorageJSON": auth.StorageJSON,
			"Metadata": auth.Metadata, "host_callback_id": "cache-model",
		}, call)
		done <- struct {
			value any
			err   error
		}{value, err}
	}()
	<-entered
	cancel()
	close(release)
	got := <-done
	if got.err != nil {
		t.Fatalf("cached rotation was discarded on cancelled discovery: %v", got.err)
	}
	resp := got.value.(workbuddy.ModelResponse)
	if resp.AuthUpdate.Metadata["access_token"] != "access-2" || resp.AuthUpdate.Metadata["refresh_token"] != "refresh-2" {
		t.Fatalf("cached rotation AuthUpdate = %+v", resp.AuthUpdate.Metadata)
	}
	mu.Lock()
	defer mu.Unlock()
	if refreshes != 1 {
		t.Fatalf("upstream refreshes = %d, want 1 cached rotation", refreshes)
	}
}

// A cancelled dashboard must return an error and leave the paid-after-free
// guard cache intact instead of returning blank rows and dropping peers.
func TestAudit3CancelledDashboardKeepsGuardAndReturnsError(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	if err := s.Reconfigure([]byte("block_paid_after_free: true\nsmart_model_aggregation: true\n")); err != nil {
		t.Fatal(err)
	}
	auths := make([]workbuddy.AuthData, 6)
	for i := range auths {
		auths[i] = guardTestAuth(t, "workbuddy", "dashboard-"+string(rune('a'+i)), nil)
	}
	h := newFakeHostHarness(t, auths)
	catalog := freeGuardCatalogFreeVariant
	h.handler = func(method, reqURL string, body []byte) (int, []byte) {
		if strings.HasSuffix(reqURL, "/v3/config") {
			return 200, []byte(`{"code":0,"data":` + catalog + `}`)
		}
		return 404, []byte(`{}`)
	}
	// The last account (f, the sixth) observes free then paid, creating a guard marker.
	freeGuardPanelRefreshIndex(t, s, h, "workbuddy-f")
	catalog = freeGuardCatalogPaidOnly
	freeGuardPanelRefreshIndex(t, s, h, "workbuddy-f")

	authA := freeGuardHostAuth(t, s, h, "workbuddy-a")
	upstream := 0
	if _, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(authA, "wb/hy4flash", guardChatPayload()), guardExecuteCall(h, &upstream)); err == nil || upstream != 0 {
		t.Fatalf("peer guard missing before dashboard: err=%v upstream=%d", err, upstream)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	gets := 0
	opened := false
	call := func(method string, raw []byte) ([]byte, error) {
		if method == "host.auth.get" {
			mu.Lock()
			gets++
			n := gets
			if n <= 4 {
				if n == 4 && !opened {
					opened = true
					close(entered)
				}
				mu.Unlock()
				<-release
				return h.call(method, raw)
			}
			mu.Unlock()
		}
		return h.call(method, raw)
	}
	ctx, cancel := context.WithCancel(context.Background())
	type outcome struct {
		res workbuddy.ManagementResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := s.HandleManagement(ctx, "cancel-dashboard", call, http.MethodGet, "/v0/management/plugins/cpa-workbuddy/dashboard", nil, nil, "0.2.3")
		done <- outcome{res, err}
	}()
	<-entered
	cancel()
	close(release)
	got := <-done
	var detail *workbuddy.Error
	if !errors.As(got.err, &detail) || detail.Code != "request_cancelled" || detail.HTTPStatus != 408 {
		t.Fatalf("cancelled dashboard = status %d err %v, want request_cancelled/408", got.res.StatusCode, got.err)
	}
	upstream = 0
	if _, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(authA, "wb/hy4flash", guardChatPayload()), guardExecuteCall(h, &upstream)); err == nil || upstream != 0 {
		t.Fatalf("cancelled dashboard dropped peer guard: err=%v upstream=%d", err, upstream)
	}
}

// Discovery failures must not make consumers ignore the retained snapshot.
// This protects both the paid-after-free guard and the free-model quota
// exemption, including when authentication was explicitly rejected.
func TestAudit3DiscoveryFailureConsumersUseRetainedSnapshot(t *testing.T) {
	for _, reason := range []string{"missing_cli_config", "auth_rejected"} {
		t.Run(reason, func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			if err := s.Reconfigure([]byte("block_paid_after_free: true\nsmart_model_aggregation: true\nmin_credit_threshold: 5\nquota_guard_ttl_seconds: 300\n")); err != nil {
				t.Fatal(err)
			}
			authA := guardTestAuth(t, "workbuddy", "failure-guard", nil)
			authB := guardTestAuth(t, "workbuddy", "failure-free", nil)
			h := newFakeHostHarness(t, []workbuddy.AuthData{authA, authB})
			catalog := freeGuardCatalogFreeVariant
			remaining := 100.0
			quota := guardQuotaHandler(remaining)
			h.handler = func(method, reqURL string, body []byte) (int, []byte) {
				if strings.HasSuffix(reqURL, "/v3/config") {
					return 200, []byte(`{"code":0,"data":` + catalog + `}`)
				}
				return quota(method, reqURL, body)
			}
			// Seed snapshots on the host: A free then paid (guard history),
			// B still free.
			freeGuardPanelRefreshIndex(t, s, h, "workbuddy-a")
			freeGuardPanelRefreshIndex(t, s, h, "workbuddy-b")
			catalog = freeGuardCatalogPaidOnly
			freeGuardPanelRefreshIndex(t, s, h, "workbuddy-a")

			var failCall hostCall
			if reason == "auth_rejected" {
				failCall = func(method string, raw []byte) ([]byte, error) {
					if method == "host.http.do" {
						var req httpRequest
						if err := json.Unmarshal(raw, &req); err != nil {
							return nil, err
						}
						if strings.HasSuffix(req.URL, "/v3/config") {
							body, _ := json.Marshal(map[string]any{"error": "unauthorized"})
							return json.Marshal(map[string]any{"ok": true, "result": map[string]any{
								"StatusCode": 401,
								"Headers":    map[string][]string{"WWW-Authenticate": {`Bearer error="invalid_token"`}},
								"Body":       body,
							}})
						}
					}
					return h.call(method, raw)
				}
			} else {
				failCall = func(method string, raw []byte) ([]byte, error) {
					if method == "host.http.do" {
						var req httpRequest
						if err := json.Unmarshal(raw, &req); err == nil && strings.HasSuffix(req.URL, "/v3/config") {
							return success(json.RawMessage(`{"agents":[{"name":"compact","models":[]}],"models":[]}`))
						}
					}
					return h.call(method, raw)
				}
			}

			for _, idx := range []string{"workbuddy-a", "workbuddy-b"} {
				auth := freeGuardHostAuth(t, s, h, idx)
				out, err := invoke(s, context.Background(), "model.for_auth", map[string]any{
					"AuthID": auth.ID, "AuthProvider": auth.Provider, "StorageJSON": auth.StorageJSON,
					"Metadata": auth.Metadata, "host_callback_id": "failure-discovery",
				}, failCall)
				if err != nil {
					t.Fatal(err)
				}
				resp := out.(workbuddy.ModelResponse)
				if resp.AuthUpdate.ID == "" || !strings.Contains(string(resp.AuthUpdate.StorageJSON), `"model_discovery_failure":"`+reason+`"`) {
					t.Fatalf("failure was not persisted in AuthUpdate: %s", resp.AuthUpdate.StorageJSON)
				}
				var stored map[string]any
				if err := json.Unmarshal(resp.AuthUpdate.StorageJSON, &stored); err != nil {
					t.Fatal(err)
				}
				h.mu.Lock()
				h.authMap[idx]["json"] = stored
				h.mu.Unlock()
			}

			h.handler = func(method, reqURL string, body []byte) (int, []byte) {
				return guardQuotaHandler(100)(method, reqURL, body)
			}
			authNow := freeGuardHostAuth(t, s, h, "workbuddy-a")
			upstream := 0
			_, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(authNow, "wb/hy4flash", guardChatPayload()), guardExecuteCall(h, &upstream))
			if detail, ok := errors.AsType[*workbuddy.Error](err); !ok || detail.Code != "paid_model_blocked" || upstream != 0 {
				t.Fatalf("guard failed open after %s: err=%v upstream=%d", reason, err, upstream)
			}
			if res := freeGuardAllowPaid(t, s, h, "hy4flash"); res.StatusCode != http.StatusOK {
				t.Fatalf("allow-paid after %s: status=%d body=%s", reason, res.StatusCode, res.Body)
			}

			// B's model is still free; low credits must not reject it.
			h.handler = func(method, reqURL string, body []byte) (int, []byte) {
				return guardQuotaHandler(0)(method, reqURL, body)
			}
			authFree := freeGuardHostAuth(t, s, h, "workbuddy-b")
			upstream = 0
			if _, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(authFree, "wb/hy4flash", guardChatPayload()), guardExecuteCall(h, &upstream)); err != nil {
				t.Fatalf("free model lost exemption after %s: %v", reason, err)
			}
			if upstream != 1 {
				t.Fatalf("free model upstream after %s = %d, want 1", reason, upstream)
			}
		})
	}
}

func TestAudit3PanelAndReadmePrefixGuidanceUseRawIDs(t *testing.T) {
	page := string(workbuddy.PanelHTML())
	for _, old := range []string{
		"Clients can still send prefixed requests when prefixes are off.",
		"Requests can still use the wb/ prefix.",
		"Requests can still use the wb-ai/ prefix.",
	} {
		if strings.Contains(page, old) {
			t.Errorf("panel still says prefixed requests work with prefix off: %q", old)
		}
	}
	for _, want := range []string{"use those raw IDs in requests", "Use the raw IDs in requests.", "without wb/", "without wb-ai/"} {
		if !strings.Contains(page, want) {
			t.Errorf("panel is missing raw-ID guidance %q", want)
		}
	}
	raw, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	readme := string(raw)
	for _, old := range []string{"Prefixed requests remain backward compatible.", "keep using the prefixed ID"} {
		if strings.Contains(readme, old) {
			t.Errorf("README still promises prefixed requests with prefix off: %q", old)
		}
	}
	for _, want := range []string{"when a site’s prefix is off", "only the raw model IDs", "use those raw IDs in requests"} {
		if !strings.Contains(strings.ToLower(readme), strings.ToLower(want)) {
			t.Errorf("README is missing raw-ID guidance %q", want)
		}
	}
}
