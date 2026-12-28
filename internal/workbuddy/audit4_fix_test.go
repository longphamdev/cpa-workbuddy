package workbuddy_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"cpa-workbuddy/internal/workbuddy"
)

// A disabled peer must stop blocking while disabled, but its persisted
// paid-after-free history must survive until the peer is re-enabled or removed
// from the host list.
func TestAudit4F1ReenabledPeerRetainsPaidAfterFreeGuard(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	if err := s.Reconfigure([]byte("block_paid_after_free: true\nsmart_model_aggregation: true\n")); err != nil {
		t.Fatal(err)
	}
	authA := guardTestAuth(t, "workbuddy", "reenable-a", nil)
	authB := guardTestAuth(t, "workbuddy", "reenable-b", nil)
	h := newFakeHostHarness(t, []workbuddy.AuthData{authA, authB})
	catalog := freeGuardCatalogFreeVariant
	setFreeGuardCatalog(h, &catalog)

	// B observes the model as free, then as paid, creating its guard history.
	freeGuardPanelRefreshIndex(t, s, h, "workbuddy-b")
	catalog = freeGuardCatalogPaidOnly
	freeGuardPanelRefreshIndex(t, s, h, "workbuddy-b")

	authA = freeGuardHostAuth(t, s, h, "workbuddy-a")
	upstream := 0
	if _, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(authA, "wb/hy4flash", guardChatPayload()), guardExecuteCall(h, &upstream)); err == nil || upstream != 0 {
		t.Fatalf("enabled peer did not block: err=%v upstream=%d", err, upstream)
	}

	setDisabled := func(disabled bool) {
		t.Helper()
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, entry := range h.files {
			if entry["auth_index"] == "workbuddy-b" {
				entry["disabled"] = disabled
				return
			}
		}
		t.Fatal("workbuddy-b host entry not found")
	}

	setDisabled(true)
	upstream = 0
	if _, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(authA, "wb/hy4flash", guardChatPayload()), guardExecuteCall(h, &upstream)); err != nil || upstream != 1 {
		t.Fatalf("disabled peer blocked request: err=%v upstream=%d", err, upstream)
	}

	setDisabled(false)
	upstream = 0
	_, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(authA, "wb/hy4flash", guardChatPayload()), guardExecuteCall(h, &upstream))
	if detail, ok := errors.AsType[*workbuddy.Error](err); !ok || detail.Code != "paid_model_blocked" || upstream != 0 {
		t.Fatalf("re-enabled peer lost its guard history: err=%v upstream=%d", err, upstream)
	}

	// A dashboard load while the peer is disabled must retain the same history.
	setDisabled(true)
	freeGuardDashboard(t, s, h)
	setDisabled(false)
	upstream = 0
	_, err = invoke(s, context.Background(), "executor.execute", requestProtocolInput(authA, "wb/hy4flash", guardChatPayload()), guardExecuteCall(h, &upstream))
	if detail, ok := errors.AsType[*workbuddy.Error](err); !ok || detail.Code != "paid_model_blocked" || upstream != 0 {
		t.Fatalf("dashboard while disabled dropped peer guard history: err=%v upstream=%d", err, upstream)
	}

	// Removal from the host list forgets the peer's runtime memory.
	h.mu.Lock()
	kept := h.files[:0]
	for _, entry := range h.files {
		if entry["auth_index"] != "workbuddy-b" {
			kept = append(kept, entry)
		}
	}
	h.files = kept
	h.mu.Unlock()
	upstream = 0
	if _, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(authA, "wb/hy4flash", guardChatPayload()), guardExecuteCall(h, &upstream)); err != nil || upstream != 1 {
		t.Fatalf("removed peer was not forgotten: err=%v upstream=%d", err, upstream)
	}
}

func audit4RefreshCredential(t *testing.T, uid string) workbuddy.AuthData {
	t.Helper()
	s := workbuddy.New()
	defer s.Close()
	return namedCredential(t, s, map[string]any{
		"site": "workbuddy", "uid": uid, "access_token": "access-1", "refresh_token": "refresh-1",
		"expires_at":         time.Now().Add(time.Minute).UTC().Format(time.RFC3339),
		"refresh_expires_at": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339),
	}, "workbuddy-a.json")
}

func audit4RefreshHandler(h *fakeHostHarness) {
	h.handler = func(method, reqURL string, body []byte) (int, []byte) {
		switch {
		case strings.HasSuffix(reqURL, "/v2/plugin/auth/token/refresh"):
			return 200, []byte(`{"code":0,"data":{"accessToken":"access-2","refreshToken":"refresh-2","expiresIn":3600,"refreshExpiresIn":7200}}`)
		case strings.HasSuffix(reqURL, "/v3/config"):
			return 200, []byte(`{"code":0,"data":{"agents":[{"name":"cli","models":["hy4flash"]}],"models":[{"id":"hy4flash"}]}}`)
		case strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-summary"):
			return 200, []byte(`{"code":0,"data":{"IsPaidUser":false,"CreditGroups":[{"Kind":"plan_base","CycleTotalCapacity":"500","CycleUsedCapacity":"100","CycleRemainCapacity":"400"}]}}`)
		case strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-paid-packages"), strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-free-packages"):
			return 200, []byte(`{"code":0,"data":{"Accounts":[],"TotalCount":0}}`)
		}
		return 404, []byte(`{}`)
	}
}

func audit4RefreshOnce(t *testing.T, s *workbuddy.Service, h *fakeHostHarness) {
	t.Helper()
	if _, err := invoke(s, context.Background(), "quota.fetch", map[string]any{
		"auth_index": "workbuddy-a", "host_callback_id": "audit4-refresh",
	}, h.call); err != nil {
		t.Fatal(err)
	}
}

func TestAudit4F2OneFailedSaveThenImmediateClose(t *testing.T) {
	s := workbuddy.New()
	auth := audit4RefreshCredential(t, "f2-one-failure")
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	audit4RefreshHandler(h)
	var mu sync.Mutex
	saves := 0
	h.callOverride = func(method string) ([]byte, error, bool) {
		if method != "host.auth.save" {
			return nil, nil, false
		}
		mu.Lock()
		saves++
		n := saves
		mu.Unlock()
		if n == 1 {
			return nil, errors.New("isolated first save failure"), true
		}
		return nil, nil, false
	}
	audit4RefreshOnce(t, s, h)
	s.Close()
	stored := auditAuthJSON(t, h, "workbuddy-a")
	if stored["access_token"] != "access-2" || stored["refresh_token"] != "refresh-2" {
		t.Fatalf("one failed save then immediate close lost rotation: %+v", stored)
	}
	mu.Lock()
	attempts := saves
	mu.Unlock()
	if attempts < 2 {
		t.Fatalf("save attempts = %d, want prompt retry", attempts)
	}
}

func TestAudit4F2CloseFlushesUnsavedRotation(t *testing.T) {
	s := workbuddy.New()
	auth := audit4RefreshCredential(t, "f2-close-flush")
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	audit4RefreshHandler(h)
	var mu sync.Mutex
	failing := true
	saves := 0
	h.callOverride = func(method string) ([]byte, error, bool) {
		if method != "host.auth.save" {
			return nil, nil, false
		}
		mu.Lock()
		saves++
		fail := failing
		mu.Unlock()
		if fail {
			return nil, errors.New("isolated save failure"), true
		}
		return nil, nil, false
	}
	audit4RefreshOnce(t, s, h)
	mu.Lock()
	beforeClose := saves
	failing = false
	mu.Unlock()
	s.Close()
	mu.Lock()
	afterClose := saves
	mu.Unlock()
	if afterClose <= beforeClose {
		t.Fatalf("close made no last save attempt: before=%d after=%d", beforeClose, afterClose)
	}
	stored := auditAuthJSON(t, h, "workbuddy-a")
	if stored["access_token"] != "access-2" || stored["refresh_token"] != "refresh-2" {
		t.Fatalf("close flush did not persist rotation: %+v", stored)
	}
}

func TestAudit4F2CloseSaveKeepsFailing(t *testing.T) {
	s := workbuddy.New()
	auth := audit4RefreshCredential(t, "f2-close-fail")
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	audit4RefreshHandler(h)
	var mu sync.Mutex
	saves := 0
	h.callOverride = func(method string) ([]byte, error, bool) {
		if method != "host.auth.save" {
			return nil, nil, false
		}
		mu.Lock()
		saves++
		mu.Unlock()
		return nil, errors.New("isolated persistent save failure"), true
	}
	audit4RefreshOnce(t, s, h)
	mu.Lock()
	beforeClose := saves
	mu.Unlock()
	start := time.Now()
	s.Close()
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("close with failing save took %s, want prompt return", elapsed)
	}
	mu.Lock()
	afterClose := saves
	mu.Unlock()
	if afterClose <= beforeClose {
		t.Fatalf("close made no last save attempt: before=%d after=%d", beforeClose, afterClose)
	}
	stored := auditAuthJSON(t, h, "workbuddy-a")
	if stored["refresh_token"] != "refresh-1" {
		t.Fatalf("failed close save unexpectedly changed host: %+v", stored)
	}
	h.mu.Lock()
	logs := slicesCloneLogs(h.calls)
	h.mu.Unlock()
	for _, line := range logs {
		if strings.Contains(line, "refresh-2") || strings.Contains(line, "access-2") {
			t.Fatal("token value leaked into host log or error")
		}
	}
}

func slicesCloneLogs(values []string) []string {
	out := make([]string, len(values))
	copy(out, values)
	return out
}

func TestAudit4F2CloseSaveCallbackHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := workbuddy.New()
		auth := audit4RefreshCredential(t, "f2-close-hang")
		h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
		audit4RefreshHandler(h)
		var mu sync.Mutex
		hang := false
		saves := 0
		h.callOverride = func(method string) ([]byte, error, bool) {
			if method != "host.auth.save" {
				return nil, nil, false
			}
			mu.Lock()
			saves++
			hangNow := hang
			mu.Unlock()
			if !hangNow {
				return nil, errors.New("isolated save failure"), true
			}
			time.Sleep(5 * time.Second)
			return nil, errors.New("released"), true
		}
		audit4RefreshOnce(t, s, h)
		mu.Lock()
		hang = true
		beforeClose := saves
		mu.Unlock()
		start := time.Now()
		s.Close()
		elapsed := time.Since(start)
		if elapsed < 5*time.Second {
			t.Fatalf("close returned after %s while a started save callback was still running", elapsed)
		}
		mu.Lock()
		afterClose := saves
		mu.Unlock()
		if afterClose <= beforeClose {
			t.Fatalf("close made no last save attempt: before=%d after=%d", beforeClose, afterClose)
		}
		time.Sleep(time.Second)
		mu.Lock()
		afterReturn := saves
		mu.Unlock()
		if afterReturn != afterClose {
			t.Fatalf("close called host save after returning: before=%d after=%d", afterClose, afterReturn)
		}
		stored := auditAuthJSON(t, h, "workbuddy-a")
		if stored["refresh_token"] != "refresh-1" {
			t.Fatalf("failed close save unexpectedly changed host: %+v", stored)
		}
	})
}

// A slow host.auth.get during Close must not let the flush continue into a
// later host.auth.save after Close has returned. The in-flight get is waited
// for; the save is refused by the close gate once the deadline has passed.
func TestAudit4F2CloseDeadlineStopsNewHostCallbackAfterSlowGet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := workbuddy.New()
		auth := audit4RefreshCredential(t, "f2-slow-get")
		h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
		audit4RefreshHandler(h)
		var mu sync.Mutex
		slowGet := false
		closed := false
		var after []string
		h.callOverride = func(method string) ([]byte, error, bool) {
			switch method {
			case "host.auth.get":
				mu.Lock()
				slow := slowGet
				mu.Unlock()
				if slow {
					time.Sleep(5 * time.Second)
				}
				return nil, nil, false
			case "host.auth.save":
				return nil, errors.New("isolated save failure"), true
			}
			return nil, nil, false
		}
		call := func(method string, raw []byte) ([]byte, error) {
			mu.Lock()
			if closed {
				after = append(after, method)
			}
			mu.Unlock()
			return h.call(method, raw)
		}
		if _, err := invoke(s, context.Background(), "quota.fetch", map[string]any{
			"auth_index": "workbuddy-a", "host_callback_id": "audit4-slow-get",
		}, call); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		slowGet = true
		mu.Unlock()
		start := time.Now()
		s.Close()
		elapsed := time.Since(start)
		mu.Lock()
		closed = true
		mu.Unlock()
		time.Sleep(4 * time.Second)
		mu.Lock()
		calls := append([]string(nil), after...)
		mu.Unlock()
		if len(calls) != 0 {
			t.Fatalf("close took %s; host calls after close: %v", elapsed, calls)
		}
		if elapsed < 5*time.Second {
			t.Fatalf("close returned after %s while host.auth.get was still running", elapsed)
		}
	})
}

func TestAudit4F2CloseSaveDoesNotOverwriteNewerHostToken(t *testing.T) {
	s := workbuddy.New()
	auth := audit4RefreshCredential(t, "f2-newer-host")
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	audit4RefreshHandler(h)
	var mu sync.Mutex
	failing := true
	saves := 0
	h.callOverride = func(method string) ([]byte, error, bool) {
		if method != "host.auth.save" {
			return nil, nil, false
		}
		mu.Lock()
		saves++
		fail := failing
		mu.Unlock()
		if fail {
			return nil, errors.New("isolated save failure"), true
		}
		return nil, nil, false
	}
	audit4RefreshOnce(t, s, h)
	h.mu.Lock()
	fields := h.authMap["workbuddy-a"]["json"].(map[string]any)
	fields["access_token"] = "host-newer-access"
	fields["refresh_token"] = "host-newer-refresh"
	fields["expires_at"] = time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339Nano)
	h.mu.Unlock()
	mu.Lock()
	beforeClose := saves
	failing = false
	mu.Unlock()
	s.Close()
	mu.Lock()
	afterClose := saves
	mu.Unlock()
	if afterClose <= beforeClose {
		t.Fatalf("close made no last save attempt: before=%d after=%d", beforeClose, afterClose)
	}
	stored := auditAuthJSON(t, h, "workbuddy-a")
	if stored["access_token"] != "host-newer-access" || stored["refresh_token"] != "host-newer-refresh" {
		t.Fatalf("close save overwrote newer host token: %+v", stored)
	}
}

func TestAudit4F3DashboardRefreshReportsFreshExpiry(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	auth := namedCredential(t, s, map[string]any{
		"site": "workbuddy", "uid": "f3-dashboard", "access_token": "access-old", "refresh_token": "refresh-old",
		"expires_at":         time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
		"refresh_expires_at": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339),
	}, "workbuddy-a.json")
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	h.handler = func(method, reqURL string, body []byte) (int, []byte) {
		switch {
		case strings.HasSuffix(reqURL, "/v2/plugin/auth/token/refresh"):
			return 200, []byte(`{"code":0,"data":{"accessToken":"access-new","refreshToken":"refresh-new","expiresIn":3600,"refreshExpiresIn":7200}}`)
		case strings.HasSuffix(reqURL, "/v3/config"):
			return 200, []byte(`{"code":0,"data":{"agents":[{"name":"cli","models":["hy4flash"]}],"models":[{"id":"hy4flash"}]}}`)
		case strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-summary"):
			return 200, []byte(`{"code":0,"data":{"IsPaidUser":false,"CreditGroups":[{"Kind":"plan_base","CycleTotalCapacity":"500","CycleUsedCapacity":"100","CycleRemainCapacity":"400"}]}}`)
		case strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-paid-packages"), strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-free-packages"):
			return 200, []byte(`{"code":0,"data":{"Accounts":[],"TotalCount":0}}`)
		case strings.HasSuffix(reqURL, "/v2/billing/meter/checkin-activity-status"):
			return 200, []byte(`{"code":0,"data":{"active":false,"today_checked_in":false}}`)
		}
		return 404, []byte(`{}`)
	}
	q := url.Values{"refresh": {"1"}}
	res, err := s.HandleManagement(context.Background(), "f3-dashboard", h.call, http.MethodGet, "/v0/management/plugins/cpa-workbuddy/dashboard", q, nil, "0.2.3")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("dashboard refresh failed: status=%d err=%v body=%s", res.StatusCode, err, res.Body)
	}
	var dashboard workbuddy.DashboardResponse
	if err := json.Unmarshal(res.Body, &dashboard); err != nil {
		t.Fatal(err)
	}
	if len(dashboard.Accounts) != 1 {
		t.Fatalf("dashboard accounts = %+v", dashboard.Accounts)
	}
	item := dashboard.Accounts[0]
	stored := auditAuthJSON(t, h, "workbuddy-a")
	if stored["access_token"] != "access-new" || stored["refresh_token"] != "refresh-new" {
		t.Fatalf("dashboard did not save refreshed token: %+v", stored)
	}
	if item.TokenExpired || item.ExpiresAt == nil || !item.ExpiresAt.After(time.Now().Add(30*time.Minute)) {
		t.Fatalf("dashboard reported stale token expiry: expired=%v expires_at=%v", item.TokenExpired, item.ExpiresAt)
	}
	if item.RefreshExpAt == nil || !item.RefreshExpAt.After(time.Now().Add(time.Hour)) {
		t.Fatalf("dashboard reported stale refresh expiry: %v", item.RefreshExpAt)
	}
	if item.Quota == nil {
		t.Fatal("dashboard refresh omitted quota")
	}
}
