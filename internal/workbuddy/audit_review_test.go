package workbuddy_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"cpa-workbuddy/internal/workbuddy"
)

func TestAuditM1CredentialPublishesRefreshIntervalAndTimestamp(t *testing.T) {
	for _, tc := range []struct {
		name       string
		remaining  time.Duration
		minSeconds int64
		maxSeconds int64
	}{
		{name: "30-days", remaining: 30 * 24 * time.Hour, minSeconds: int64((time.Hour) / time.Second), maxSeconds: int64((16 * 24 * time.Hour) / time.Second)},
		{name: "3-minutes", remaining: 3 * time.Minute, minSeconds: int64((5 * time.Minute) / time.Second), maxSeconds: int64((5 * time.Minute) / time.Second)},
		{name: "expired", remaining: -time.Minute, minSeconds: int64((5 * time.Minute) / time.Second), maxSeconds: int64((5 * time.Minute) / time.Second)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := refreshIdentity(t, "workbuddy", "", tc.remaining)
			raw, err := json.Marshal(auth.Metadata["refresh_interval_seconds"])
			if err != nil {
				t.Fatal(err)
			}
			var interval int64
			if err := json.Unmarshal(raw, &interval); err != nil {
				t.Fatalf("refresh interval is not numeric: %s: %v", raw, err)
			}
			if interval < tc.minSeconds || interval > tc.maxSeconds {
				t.Fatalf("refresh interval = %ds, want between %ds and %ds", interval, tc.minSeconds, tc.maxSeconds)
			}
			if stamp, ok := auth.Metadata["last_refreshed_at"].(string); !ok || stamp == "" {
				t.Fatalf("missing last_refreshed_at metadata: %+v", auth.Metadata)
			} else if _, err := time.Parse(time.RFC3339Nano, stamp); err != nil {
				t.Fatalf("last_refreshed_at = %q: %v", stamp, err)
			}
		})
	}
}

func TestAuditH1CancellationCapableHostKeepsRotatedToken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := workbuddy.New()
		defer s.Close()
		auth := namedCredential(t, s, map[string]any{
			"site": "workbuddy", "uid": "cancel-user", "access_token": "access-1", "refresh_token": "refresh-1",
			"expires_at":         time.Now().Add(2 * time.Minute).UTC().Format(time.RFC3339),
			"refresh_expires_at": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339),
		}, "workbuddy-a.json")
		h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
		var mu sync.Mutex
		nextOp := 0
		refreshOp := ""
		cancels := make(map[string]int)
		cancelledRefresh := make(chan struct{})
		var cancelRefreshOnce sync.Once
		h.handler = func(method, reqURL string, body []byte) (int, []byte) {
			switch {
			case strings.HasSuffix(reqURL, "/v2/plugin/auth/token/refresh"):
				select {
				case <-time.After(time.Second):
					return 200, []byte(`{"code":0,"data":{"accessToken":"access-2","refreshToken":"refresh-2","expiresIn":3600,"refreshExpiresIn":7200}}`)
				case <-cancelledRefresh:
					return 499, []byte(`{"error":"cancelled"}`)
				}
			case strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-summary"):
				return 200, []byte(`{"code":0,"data":{"IsPaidUser":false,"CreditGroups":[{"Kind":"plan_base","CycleTotalCapacity":"500","CycleUsedCapacity":"100","CycleRemainCapacity":"400"}]}}`)
			case strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-paid-packages"), strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-free-packages"):
				return 200, []byte(`{"code":0,"data":{"Accounts":[],"TotalCount":0}}`)
			}
			return 404, []byte(`{}`)
		}
		call := func(method string, raw []byte) ([]byte, error) {
			switch method {
			case "host.http.operation_open":
				mu.Lock()
				nextOp++
				id := fmt.Sprintf("op-%d", nextOp)
				mu.Unlock()
				return json.Marshal(map[string]any{"ok": true, "result": map[string]any{"operation_id": id}})
			case "host.http.cancel":
				var req struct {
					OperationID string `json:"operation_id"`
				}
				if err := json.Unmarshal(raw, &req); err != nil {
					return nil, err
				}
				mu.Lock()
				cancels[req.OperationID]++
				op := refreshOp
				mu.Unlock()
				if op != "" && req.OperationID == op {
					cancelRefreshOnce.Do(func() { close(cancelledRefresh) })
				}
				return []byte(`{"ok":true,"result":{}}`), nil
			case "host.http.do":
				var req struct {
					URL         string `json:"url"`
					OperationID string `json:"operation_id"`
				}
				if err := json.Unmarshal(raw, &req); err != nil {
					return nil, err
				}
				if strings.HasSuffix(req.URL, "/v2/plugin/auth/token/refresh") {
					mu.Lock()
					refreshOp = req.OperationID
					mu.Unlock()
				}
			}
			return h.call(method, raw)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		_, _ = invoke(s, ctx, "quota.fetch", map[string]any{"auth_index": "workbuddy-a", "host_callback_id": "h1-cancellable"}, call)
		stored := auditAuthJSON(t, h, "workbuddy-a")
		if stored["refresh_token"] != "refresh-2" || stored["access_token"] != "access-2" {
			t.Fatalf("cancellation-capable host lost rotated token: %+v", stored)
		}
		mu.Lock()
		op := refreshOp
		cancelCount := cancels[op]
		mu.Unlock()
		if op == "" {
			t.Fatal("refresh operation was not opened with the host")
		}
		if cancelCount != 0 {
			t.Fatalf("caller timeout cancelled the in-flight refresh operation %s (%d cancels)", op, cancelCount)
		}
	})
}

func TestAuditH1RefreshRequestHasOwnUpperTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := workbuddy.New()
		defer s.Close()
		auth := namedCredential(t, s, map[string]any{
			"site": "workbuddy", "uid": "stall-user", "access_token": "access-1", "refresh_token": "refresh-1",
			"expires_at":         time.Now().Add(3 * time.Minute).UTC().Format(time.RFC3339),
			"refresh_expires_at": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339),
		}, "workbuddy-a.json")
		var mu sync.Mutex
		nextOp := 0
		refreshOp := ""
		cancels := make(map[string]int)
		cancelled := make(chan struct{})
		var closeOnce sync.Once
		h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
		h.handler = func(method, reqURL string, body []byte) (int, []byte) {
			if strings.HasSuffix(reqURL, "/v2/plugin/auth/token/refresh") {
				<-cancelled
				return 499, []byte(`{"error":"cancelled"}`)
			}
			return 404, []byte(`{}`)
		}
		call := func(method string, raw []byte) ([]byte, error) {
			switch method {
			case "host.http.operation_open":
				mu.Lock()
				nextOp++
				id := fmt.Sprintf("op-%d", nextOp)
				mu.Unlock()
				return json.Marshal(map[string]any{"ok": true, "result": map[string]any{"operation_id": id}})
			case "host.http.cancel":
				var req struct {
					OperationID string `json:"operation_id"`
				}
				if err := json.Unmarshal(raw, &req); err != nil {
					return nil, err
				}
				mu.Lock()
				cancels[req.OperationID]++
				op := refreshOp
				mu.Unlock()
				if op != "" && req.OperationID == op {
					closeOnce.Do(func() { close(cancelled) })
				}
				return []byte(`{"ok":true,"result":{}}`), nil
			case "host.http.do":
				var req struct {
					URL         string `json:"url"`
					OperationID string `json:"operation_id"`
				}
				if err := json.Unmarshal(raw, &req); err != nil {
					return nil, err
				}
				if strings.HasSuffix(req.URL, "/v2/plugin/auth/token/refresh") {
					mu.Lock()
					refreshOp = req.OperationID
					mu.Unlock()
				}
			}
			return h.call(method, raw)
		}
		start := time.Now()
		_, err := invoke(s, context.Background(), "auth.refresh", refreshWire(auth), call)
		if err == nil {
			t.Fatal("stalled refresh unexpectedly succeeded")
		}
		if elapsed := time.Since(start); elapsed < 30*time.Second {
			t.Fatalf("own refresh timeout fired after %s, want at least 30s", elapsed)
		}
		mu.Lock()
		op := refreshOp
		cancelCount := cancels[op]
		mu.Unlock()
		if op == "" || cancelCount != 1 {
			t.Fatalf("stalled refresh operation=%q cancelCount=%d, want one host cancel", op, cancelCount)
		}
	})
}

func TestAuditM2InlineFallbackLoadsWithoutSavingUnknownFile(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	auth := namedCredential(t, s, map[string]any{
		"site": "workbuddy", "uid": "fallback-user", "access_token": "access-1", "refresh_token": "refresh-1",
		"expires_at":         time.Now().Add(time.Minute).UTC().Format(time.RFC3339),
		"refresh_expires_at": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339),
	}, "renamed.json")
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	h.handler = func(method, reqURL string, body []byte) (int, []byte) {
		switch {
		case strings.HasSuffix(reqURL, "/v2/plugin/auth/token/refresh"):
			return 200, []byte(`{"code":0,"data":{"accessToken":"access-2","refreshToken":"refresh-2","expiresIn":3600,"refreshExpiresIn":7200}}`)
		case strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-summary"):
			return 200, []byte(`{"code":0,"data":{"IsPaidUser":false,"CreditGroups":[{"Kind":"plan_base","CycleTotalCapacity":"500","CycleUsedCapacity":"100","CycleRemainCapacity":"400"}]}}`)
		case strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-paid-packages"), strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-free-packages"):
			return 200, []byte(`{"code":0,"data":{"Accounts":[],"TotalCount":0}}`)
		}
		return 404, []byte(`{}`)
	}
	var mu sync.Mutex
	saveCalls := 0
	call := func(method string, raw []byte) ([]byte, error) {
		switch method {
		case "host.auth.get":
			return nil, errors.New("host lookup unavailable")
		case "host.auth.save":
			mu.Lock()
			saveCalls++
			mu.Unlock()
			return nil, errors.New("unexpected save to unknown file")
		}
		return h.call(method, raw)
	}
	if _, err := invoke(s, context.Background(), "quota.fetch", map[string]any{
		"auth_index": "workbuddy-a", "storage_json": auth.StorageJSON, "host_callback_id": "m2-fallback",
	}, call); err != nil {
		t.Fatalf("inline fallback quota fetch failed: %v", err)
	}
	mu.Lock()
	saves := saveCalls
	mu.Unlock()
	if saves != 0 {
		t.Fatalf("inline fallback attempted %d host saves without a known filename", saves)
	}
	stored := auditAuthJSON(t, h, "workbuddy-a")
	if stored["refresh_token"] != "refresh-1" {
		t.Fatalf("inline fallback wrote unknown host file: %+v", stored)
	}
}

func TestAuditPanelRendersTransferWarningAsPlainText(t *testing.T) {
	page := string(workbuddy.PanelHTML())
	for _, want := range []string{"account.warning", "warning.textContent = account.warning", "transfer-preview-warning"} {
		if !strings.Contains(page, want) {
			t.Fatalf("panel transfer preview does not display preview warnings as text: missing %q", want)
		}
	}
}

func TestAuditH1SaveTokenConflictIsNotMarkedSaved(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := workbuddy.New()
		defer s.Close()
		auth := namedCredential(t, s, map[string]any{
			"site": "workbuddy", "uid": "conflict-user", "access_token": "access-1", "refresh_token": "refresh-1",
			"expires_at":         time.Now().Add(time.Minute).UTC().Format(time.RFC3339),
			"refresh_expires_at": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339),
		}, "workbuddy-a.json")
		h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
		refreshes := 0
		h.handler = func(method, reqURL string, body []byte) (int, []byte) {
			switch {
			case strings.HasSuffix(reqURL, "/v2/plugin/auth/token/refresh"):
				refreshes++
				h.mu.Lock()
				fields := h.authMap["workbuddy-a"]["json"].(map[string]any)
				fields["access_token"] = "host-access"
				fields["refresh_token"] = "host-refresh"
				fields["expires_at"] = time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
				h.mu.Unlock()
				return 200, []byte(`{"code":0,"data":{"accessToken":"access-2","refreshToken":"refresh-2","expiresIn":3600,"refreshExpiresIn":7200}}`)
			case strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-summary"):
				return 200, []byte(`{"code":0,"data":{"IsPaidUser":false,"CreditGroups":[{"Kind":"plan_base","CycleTotalCapacity":"500","CycleUsedCapacity":"100","CycleRemainCapacity":"400"}]}}`)
			case strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-paid-packages"), strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-free-packages"):
				return 200, []byte(`{"code":0,"data":{"Accounts":[],"TotalCount":0}}`)
			}
			return 404, []byte(`{}`)
		}
		if _, err := invoke(s, context.Background(), "quota.fetch", map[string]any{
			"auth_index": "workbuddy-a", "host_callback_id": "h1-conflict",
		}, h.call); err != nil {
			t.Fatal(err)
		}
		stored := auditAuthJSON(t, h, "workbuddy-a")
		if stored["refresh_token"] != "host-refresh" || stored["access_token"] != "host-access" {
			t.Fatalf("conflicting host tokens were overwritten: %+v", stored)
		}
		time.Sleep(2 * time.Minute)
		got, err := invoke(s, context.Background(), "auth.refresh", refreshWire(auth), h.call)
		if err != nil {
			t.Fatal(err)
		}
		if refreshes != 1 {
			t.Fatalf("refresh count = %d, want 1; unwritten rotation was discarded after being marked saved", refreshes)
		}
		if got.(workbuddy.RefreshResponse).Auth.Metadata["refresh_token"] != "refresh-2" {
			t.Fatalf("retained rotation = %+v, want refresh-2", got)
		}
	})
}

func TestAuditConcurrentRefreshAndSaveProtectRotationCache(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	auth := namedCredential(t, s, map[string]any{
		"site": "workbuddy", "uid": "race-user", "access_token": "access-0", "refresh_token": "refresh-0",
		"expires_at":         time.Now().Add(time.Minute).UTC().Format(time.RFC3339),
		"refresh_expires_at": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339),
	}, "workbuddy-a.json")
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	var seqMu sync.Mutex
	seq := 0
	h.handler = func(method, reqURL string, body []byte) (int, []byte) {
		switch {
		case strings.HasSuffix(reqURL, "/v2/plugin/auth/token/refresh"):
			seqMu.Lock()
			seq++
			n := seq
			seqMu.Unlock()
			return 200, fmt.Appendf(nil, `{"code":0,"data":{"accessToken":"access-%d","refreshToken":"refresh-%d","expiresIn":60,"refreshExpiresIn":7200}}`, n, n)
		case strings.HasSuffix(reqURL, "/v3/config"):
			return 200, []byte(`{"code":0,"data":{"agents":[{"name":"cli","models":["hy4flash"]}],"models":[{"id":"hy4flash","credits":"x0.00"}]}}`)
		case strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-summary"):
			return 200, []byte(`{"code":0,"data":{"IsPaidUser":false,"CreditGroups":[{"Kind":"plan_base","CycleTotalCapacity":"500","CycleUsedCapacity":"100","CycleRemainCapacity":"400"}]}}`)
		case strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-paid-packages"), strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-free-packages"):
			return 200, []byte(`{"code":0,"data":{"Accounts":[],"TotalCount":0}}`)
		}
		return 404, []byte(`{}`)
	}
	raw, err := json.Marshal(auth.Metadata)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	const refreshers = 40
	variants := make([]workbuddy.AuthData, refreshers)
	for i := range variants {
		fields["credential_generation"] = fmt.Sprintf("race-generation-%d", i)
		variantRaw, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		variants[i] = parseRefreshAuth(t, variantRaw)
	}
	errs := make(chan error, refreshers+4)
	var wg sync.WaitGroup
	wg.Go(func() {
		for _, variant := range variants {
			if _, err := invoke(s, context.Background(), "auth.refresh", refreshWire(variant), h.call); err != nil {
				errs <- err
				return
			}
		}
	})
	for range 4 {
		wg.Go(func() {
			for range 15 {
				if _, err := invoke(s, context.Background(), "quota.fetch", map[string]any{
					"auth_index": "workbuddy-a", "host_callback_id": "race-save",
				}, h.call); err != nil {
					errs <- err
					return
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent refresh/save failed: %v", err)
	}
}
