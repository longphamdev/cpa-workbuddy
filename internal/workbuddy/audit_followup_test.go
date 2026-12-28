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
	"time"

	"cpa-workbuddy/internal/workbuddy"
)

func TestFollowupCancelCallbackJoinedBeforeOperationAndClose(t *testing.T) {
	s := workbuddy.New()
	auth := namedCredential(t, s, map[string]any{
		"site": "workbuddy", "uid": "cancel-callback-user",
		"access_token": "cancel-access", "expires_at": "2030-01-01T00:00:00Z",
	}, "cancel.json")
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	doEntered := make(chan struct{})
	abortDo := make(chan struct{})
	cancelEntered := make(chan struct{})
	cancelRelease := make(chan struct{})
	var doOnce, cancelOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(cancelRelease) }) }
	defer release()
	h.callOverride = func(method string) ([]byte, error, bool) {
		switch method {
		case "host.http.operation_open":
			return []byte(`{"ok":true,"result":{"operation_id":"op-followup"}}`), nil, true
		case "host.http.do":
			doOnce.Do(func() { close(doEntered) })
			<-abortDo
			return nil, errors.New("simulated host abort"), true
		case "host.http.cancel":
			cancelOnce.Do(func() { close(cancelEntered) })
			<-cancelRelease
			return []byte(`{"ok":true,"result":{}}`), nil, true
		}
		return nil, nil, false
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	opDone := make(chan struct{})
	go func() {
		_, _ = invoke(s, ctx, "model.for_auth", map[string]any{
			"AuthID": auth.ID, "AuthProvider": auth.Provider, "StorageJSON": auth.StorageJSON,
			"Metadata": auth.Metadata, "host_callback_id": "followup-cancel",
		}, h.call)
		close(opDone)
	}()
	select {
	case <-doEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("model request did not enter host.http.do")
	}
	cancel()
	select {
	case <-cancelEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("host.http.cancel callback did not start")
	}
	close(abortDo)

	closeStarted := make(chan struct{})
	closeDone := make(chan struct{})
	go func() {
		close(closeStarted)
		s.Close()
		close(closeDone)
	}()
	<-closeStarted
	select {
	case <-opDone:
		release()
		<-closeDone
		t.Fatal("operation returned while host.http.cancel callback was still running")
	case <-closeDone:
		release()
		<-opDone
		t.Fatal("Close returned while host.http.cancel callback was still running")
	case <-time.After(150 * time.Millisecond):
	}
	release()
	select {
	case <-opDone:
	case <-time.After(2 * time.Second):
		t.Fatal("operation did not finish after cancel callback was released")
	}
	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not finish after cancel callback was released")
	}
}

func TestFollowupImportWithoutRefreshTokenKeepsRefreshExpiry(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	h := newFakeHostHarness(t, []workbuddy.AuthData{parsedIdentity(t, "workbuddy", "")})
	h.mu.Lock()
	fields := h.authMap["workbuddy-a"]["json"].(map[string]any)
	fields["refresh_token"] = "old-refresh"
	fields["refresh_expires_at"] = "2031-01-01T00:00:00Z"
	fields["expires_at"] = time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	h.mu.Unlock()

	body := `{"text":"[{\"access_token\":\"new-access\",\"uid\":\"person\",\"domain\":\"copilot.tencent.com\",\"refreshExpiresAt\":1514764800000}]","indexes":[0]}`
	res, err := s.HandleManagement(context.Background(), "followup-import", h.call,
		http.MethodPost, "/v0/management/plugins/cpa-workbuddy/transfer/import", url.Values{}, []byte(body), "0.2.4")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("import failed: status=%d err=%v", res.StatusCode, err)
	}
	stored := auditAuthJSON(t, h, "workbuddy-a")
	if stored["refresh_token"] != "old-refresh" {
		t.Fatalf("stored refresh token changed: got %v", stored["refresh_token"])
	}
	if stored["refresh_expires_at"] != "2031-01-01T00:00:00Z" {
		t.Fatalf("stored refresh expiry changed: got %v", stored["refresh_expires_at"])
	}

	// Supplying a refresh token still replaces the token and its expiry.
	body = `{"text":"[{\"access_token\":\"newer-access\",\"refresh_token\":\"newer-refresh\",\"uid\":\"person\",\"domain\":\"copilot.tencent.com\",\"refreshExpiresAt\":2208988800000}]","indexes":[0]}`
	res, err = s.HandleManagement(context.Background(), "followup-import-new-token", h.call,
		http.MethodPost, "/v0/management/plugins/cpa-workbuddy/transfer/import", url.Values{}, []byte(body), "0.2.4")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("second import failed: status=%d err=%v", res.StatusCode, err)
	}
	stored = auditAuthJSON(t, h, "workbuddy-a")
	if stored["refresh_token"] != "newer-refresh" {
		t.Fatalf("imported refresh token was not applied: got %v", stored["refresh_token"])
	}
	if stored["refresh_expires_at"] != time.UnixMilli(2208988800000).UTC().Format(time.RFC3339) {
		t.Fatalf("imported refresh expiry was not applied: got %v", stored["refresh_expires_at"])
	}
}

func TestFollowupSaveRefusesHostFileOfAnotherAccount(t *testing.T) {
	s := workbuddy.New()
	hostAuth := namedCredential(t, s, map[string]any{
		"site": "workbuddy", "uid": "host-account", "access_token": "host-access", "refresh_token": "host-refresh",
		"expires_at": "2030-01-01T00:00:00Z",
	}, "host-account.json")
	inlineAuth := namedCredential(t, s, map[string]any{
		"site": "workbuddy", "uid": "inline-account", "access_token": "inline-old", "refresh_token": "inline-refresh",
		"expires_at":         time.Now().Add(time.Minute).UTC().Format(time.RFC3339),
		"refresh_expires_at": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339),
	}, "inline-account.json")
	h := newFakeHostHarness(t, []workbuddy.AuthData{hostAuth})
	h.handler = func(method, reqURL string, body []byte) (int, []byte) {
		switch {
		case strings.HasSuffix(reqURL, "/v2/plugin/auth/token/refresh"):
			return 200, []byte(`{"code":0,"data":{"accessToken":"inline-new","refreshToken":"inline-new-refresh","expiresIn":3600,"refreshExpiresIn":7200}}`)
		case strings.HasSuffix(reqURL, "/v3/config"):
			return 200, []byte(`{"code":0,"data":{"agents":[{"name":"cli","models":["hy4flash"]}],"models":[{"id":"hy4flash"}]}}`)
		case strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-summary"):
			return 200, []byte(`{"code":0,"data":{"IsPaidUser":false,"CreditGroups":[{"Kind":"plan_base","CycleTotalCapacity":"500","CycleUsedCapacity":"100","CycleRemainCapacity":"400"}]}}`)
		case strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-paid-packages"), strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-free-packages"):
			return 200, []byte(`{"code":0,"data":{"Accounts":[],"TotalCount":0}}`)
		}
		return 404, []byte(`{}`)
	}
	var mu sync.Mutex
	gets := 0
	call := func(method string, raw []byte) ([]byte, error) {
		if method == "host.auth.get" {
			mu.Lock()
			gets++
			n := gets
			mu.Unlock()
			if n == 1 {
				return nil, errors.New("host lookup temporarily unavailable")
			}
		}
		return h.call(method, raw)
	}
	if _, err := invoke(s, context.Background(), "quota.fetch", map[string]any{
		"auth_index": "workbuddy-a", "storage_json": inlineAuth.StorageJSON, "host_callback_id": "followup-refuse",
	}, call); err != nil {
		t.Fatalf("quota fetch failed: %v", err)
	}
	stored := auditAuthJSON(t, h, "workbuddy-a")
	if stored["access_token"] != "host-access" || stored["refresh_token"] != "host-refresh" || stored["uid"] != "host-account" {
		t.Fatalf("host account tokens changed")
	}
	if stored["model_snapshot"] != nil {
		t.Fatalf("inline account model snapshot was written into another account file")
	}
	h.mu.Lock()
	saveCount := len(h.saved)
	h.mu.Unlock()
	if saveCount != 0 {
		t.Fatalf("host save ran %d time(s) for another account", saveCount)
	}
	mu.Lock()
	getsAfterCall := gets
	mu.Unlock()
	s.Close()
	mu.Lock()
	getsAfterClose := gets
	mu.Unlock()
	if getsAfterClose != getsAfterCall {
		t.Fatalf("Close retried refused save: gets %d -> %d", getsAfterCall, getsAfterClose)
	}
}

func TestFollowupSaveWritesSameAccountAfterInlineLookupFailure(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	auth := namedCredential(t, s, map[string]any{
		"site": "workbuddy", "uid": "same-account", "access_token": "same-old", "refresh_token": "same-refresh",
		"expires_at":         time.Now().Add(time.Minute).UTC().Format(time.RFC3339),
		"refresh_expires_at": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339),
	}, "same-account.json")
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	h.handler = func(method, reqURL string, body []byte) (int, []byte) {
		switch {
		case strings.HasSuffix(reqURL, "/v2/plugin/auth/token/refresh"):
			return 200, []byte(`{"code":0,"data":{"accessToken":"same-new","refreshToken":"same-new-refresh","expiresIn":3600,"refreshExpiresIn":7200}}`)
		case strings.HasSuffix(reqURL, "/v3/config"):
			return 200, []byte(`{"code":0,"data":{"agents":[{"name":"cli","models":["hy4flash"]}],"models":[{"id":"hy4flash"}]}}`)
		case strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-summary"):
			return 200, []byte(`{"code":0,"data":{"IsPaidUser":false,"CreditGroups":[{"Kind":"plan_base","CycleTotalCapacity":"500","CycleUsedCapacity":"100","CycleRemainCapacity":"400"}]}}`)
		case strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-paid-packages"), strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-free-packages"):
			return 200, []byte(`{"code":0,"data":{"Accounts":[],"TotalCount":0}}`)
		}
		return 404, []byte(`{}`)
	}
	var mu sync.Mutex
	gets := 0
	call := func(method string, raw []byte) ([]byte, error) {
		if method == "host.auth.get" {
			mu.Lock()
			gets++
			n := gets
			mu.Unlock()
			if n == 1 {
				return nil, errors.New("host lookup temporarily unavailable")
			}
		}
		return h.call(method, raw)
	}
	if _, err := invoke(s, context.Background(), "quota.fetch", map[string]any{
		"auth_index": "workbuddy-a", "storage_json": auth.StorageJSON, "host_callback_id": "followup-same",
	}, call); err != nil {
		t.Fatalf("quota fetch failed: %v", err)
	}
	stored := auditAuthJSON(t, h, "workbuddy-a")
	if stored["access_token"] != "same-new" || stored["refresh_token"] != "same-new-refresh" {
		t.Fatalf("renewed token was not saved for the same account")
	}
	if stored["model_snapshot"] == nil {
		t.Fatalf("same-account model snapshot was not saved")
	}
}

func TestFollowupIdentityRefusalClearedFromRetryAndCloseFlush(t *testing.T) {
	s := workbuddy.New()
	a := namedCredential(t, s, map[string]any{
		"site": "workbuddy", "uid": "retry-account-a", "access_token": "a-old", "refresh_token": "a-refresh",
		"expires_at":         time.Now().Add(time.Minute).UTC().Format(time.RFC3339),
		"refresh_expires_at": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339),
	}, "retry-account.json")
	b := namedCredential(t, s, map[string]any{
		"site": "workbuddy", "uid": "retry-account-b", "access_token": "b-access", "refresh_token": "b-refresh",
		"expires_at": "2030-01-01T00:00:00Z",
	}, "retry-account.json")
	var bFields map[string]any
	if err := json.Unmarshal(b.StorageJSON, &bFields); err != nil {
		t.Fatal(err)
	}
	h := newFakeHostHarness(t, []workbuddy.AuthData{a})
	h.handler = func(method, reqURL string, body []byte) (int, []byte) {
		switch {
		case strings.HasSuffix(reqURL, "/v2/plugin/auth/token/refresh"):
			return 200, []byte(`{"code":0,"data":{"accessToken":"a-new","refreshToken":"a-new-refresh","expiresIn":3600,"refreshExpiresIn":7200}}`)
		case strings.HasSuffix(reqURL, "/v3/config"):
			return 200, []byte(`{"code":0,"data":{"agents":[{"name":"cli","models":["hy4flash"]}],"models":[{"id":"hy4flash"}]}}`)
		case strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-summary"):
			return 200, []byte(`{"code":0,"data":{"IsPaidUser":false,"CreditGroups":[{"Kind":"plan_base","CycleTotalCapacity":"500","CycleUsedCapacity":"100","CycleRemainCapacity":"400"}]}}`)
		case strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-paid-packages"), strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-free-packages"):
			return 200, []byte(`{"code":0,"data":{"Accounts":[],"TotalCount":0}}`)
		}
		return 404, []byte(`{}`)
	}
	var mu sync.Mutex
	gets := 0
	call := func(method string, raw []byte) ([]byte, error) {
		if method == "host.auth.get" {
			mu.Lock()
			gets++
			n := gets
			mu.Unlock()
			switch n {
			case 2:
				return nil, errors.New("transient host get failure")
			case 3:
				h.mu.Lock()
				h.authMap["workbuddy-a"]["json"] = bFields
				h.mu.Unlock()
			}
		}
		return h.call(method, raw)
	}
	if _, err := invoke(s, context.Background(), "quota.fetch", map[string]any{
		"auth_index": "workbuddy-a", "host_callback_id": "followup-retry",
	}, call); err != nil {
		t.Fatalf("quota fetch failed: %v", err)
	}
	h.mu.Lock()
	saved := len(h.saved)
	h.mu.Unlock()
	if saved != 0 {
		t.Fatalf("retry saved into another account file %d time(s)", saved)
	}
	stored := auditAuthJSON(t, h, "workbuddy-a")
	if stored["access_token"] != "b-access" || stored["refresh_token"] != "b-refresh" || stored["model_snapshot"] != nil {
		t.Fatalf("another account file was modified")
	}
	mu.Lock()
	getsBeforeClose := gets
	mu.Unlock()
	s.Close()
	mu.Lock()
	getsAfterClose := gets
	mu.Unlock()
	if getsAfterClose != getsBeforeClose {
		t.Fatalf("Close flush retried refused save: gets %d -> %d", getsBeforeClose, getsAfterClose)
	}
}

func TestFollowupDashboardReportsExpiryFromProbeRefresh(t *testing.T) {
	for _, retryStatus := range []int{http.StatusOK, http.StatusInternalServerError} {
		name := "success"
		if retryStatus != http.StatusOK {
			name = "error-after-refresh"
		}
		t.Run(name, func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			auth := namedCredential(t, s, map[string]any{
				"site": "workbuddy", "uid": "dashboard-probe-user",
				"access_token": "dashboard-old", "refresh_token": "dashboard-refresh",
				"expires_at":         time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				"refresh_expires_at": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339),
			}, "dashboard-probe.json")
			h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
			var mu sync.Mutex
			checkinCalls := 0
			h.handler = func(method, reqURL string, body []byte) (int, []byte) {
				switch {
				case strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-summary"):
					return 200, []byte(`{"code":0,"data":{"IsPaidUser":false,"CreditGroups":[{"Kind":"plan_base","CycleTotalCapacity":"500","CycleUsedCapacity":"100","CycleRemainCapacity":"400"}]}}`)
				case strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-paid-packages"), strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-free-packages"):
					return 200, []byte(`{"code":0,"data":{"Accounts":[],"TotalCount":0}}`)
				case strings.HasSuffix(reqURL, "/v2/plugin/auth/token/refresh"):
					return 200, []byte(`{"code":0,"data":{"accessToken":"dashboard-new","refreshToken":"dashboard-new-refresh","expiresIn":7200,"refreshExpiresIn":14400}}`)
				case strings.HasSuffix(reqURL, "/v3/config"):
					return 200, []byte(`{"code":0,"data":{"agents":[{"name":"cli","models":["hy4flash"]}],"models":[{"id":"hy4flash"}]}}`)
				case strings.HasSuffix(reqURL, "/v2/billing/meter/checkin-activity-status"):
					mu.Lock()
					checkinCalls++
					n := checkinCalls
					mu.Unlock()
					if n == 1 {
						return 401, []byte(`{"error":"unauthorized"}`)
					}
					if retryStatus == http.StatusOK {
						return 200, []byte(`{"code":0,"data":{"active":true,"today_checked_in":true,"today_credit":5}}`)
					}
					return retryStatus, []byte(`{"code":500,"msg":"upstream unavailable"}`)
				}
				return 404, []byte(`{}`)
			}
			q := url.Values{"refresh": {"1"}}
			res, err := s.HandleManagement(context.Background(), "followup-dashboard", h.call,
				http.MethodGet, "/v0/management/plugins/cpa-workbuddy/dashboard", q, nil, "0.2.4")
			if err != nil || res.StatusCode != http.StatusOK {
				t.Fatalf("dashboard refresh failed: status=%d err=%v", res.StatusCode, err)
			}
			var dashboard workbuddy.DashboardResponse
			if err := json.Unmarshal(res.Body, &dashboard); err != nil {
				t.Fatal(err)
			}
			if len(dashboard.Accounts) != 1 {
				t.Fatalf("dashboard accounts = %d", len(dashboard.Accounts))
			}
			item := dashboard.Accounts[0]
			stored := auditAuthJSON(t, h, "workbuddy-a")
			if stored["access_token"] != "dashboard-new" || stored["refresh_token"] != "dashboard-new-refresh" {
				t.Fatalf("probe renewal was not saved")
			}
			if item.TokenExpired || item.ExpiresAt == nil || !item.ExpiresAt.After(time.Now().Add(90*time.Minute)) {
				t.Fatalf("dashboard reported stale expiry: expired=%v expires_at=%v", item.TokenExpired, item.ExpiresAt)
			}
			if item.RefreshExpAt == nil || !item.RefreshExpAt.After(time.Now().Add(3*time.Hour)) {
				t.Fatalf("dashboard reported stale refresh expiry: %v", item.RefreshExpAt)
			}
		})
	}
}
