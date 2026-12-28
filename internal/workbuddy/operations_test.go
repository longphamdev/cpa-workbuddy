package workbuddy_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"cpa-workbuddy/internal/workbuddy"
)

const managementBase = "/v0/management/plugins/cpa-workbuddy"

func manage(s *workbuddy.Service, call hostCall, method, path, body string, target any) error {
	route, err := url.Parse(managementBase + path)
	if err != nil {
		return err
	}
	res, err := s.HandleManagement(context.Background(), "cb-ops", call, method, route.Path, route.Query(), []byte(body), "test")
	if err != nil || target == nil {
		return err
	}
	return json.Unmarshal(res.Body, target)
}

// billingReply is a fixed status and body for one WorkBuddy billing path.
type billingReply struct {
	status int
	body   string
}

func billingHost(t *testing.T, site string, replies map[string]billingReply) *fakeHostHarness {
	t.Helper()
	h := newFakeHostHarness(t, []workbuddy.AuthData{parsedIdentity(t, site, "")})
	h.handler = func(_, reqURL string, _ []byte) (int, []byte) {
		for suffix, reply := range replies {
			if strings.HasSuffix(reqURL, suffix) {
				return reply.status, []byte(reply.body)
			}
		}
		return 200, []byte(`{"code":0,"data":{"Accounts":[],"TotalCount":0}}`)
	}
	return h
}

const (
	summaryPath      = "/get-user-resource-summary"
	paidPackagesPath = "/get-user-resource-paid-packages"
	freePackagesPath = "/get-user-resource-free-packages"
	checkinStatus    = "/checkin-activity-status"
	checkinSubmit    = "/daily-checkin"
	bonusPackage     = `{"PackageCode":"TCACA_code_007_nzdH5h4Nl0","CycleCapacitySizePrecise":"100","CycleCapacityRemainPrecise":"100","CycleEndTime":"2099-12-31 23:59:59"}`
)

func TestIncompleteBalanceIsAnErrorNotZero(t *testing.T) {
	planOnly := billingReply{200, `{"code":0,"data":{"IsPaidUser":false}}`}
	for name, replies := range map[string]map[string]billingReply{
		"free package list fails":      {summaryPath: planOnly, freePackagesPath: {503, `{}`}},
		"paid package list fails":      {summaryPath: planOnly, paidPackagesPath: {503, `{}`}},
		"package list has no packages": {summaryPath: planOnly, freePackagesPath: {200, `{"code":0,"data":{"TotalCount":3}}`}},
		"summary carries no balance":   {summaryPath: {200, `{"code":0,"data":{}}`}},
		"summary body is empty":        {summaryPath: {200, ``}},
	} {
		t.Run(name, func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			h := billingHost(t, "workbuddy", replies)
			if snap, err := s.FetchAccountQuota(context.Background(), "cb", h.call, "workbuddy-a", nil); err == nil {
				t.Errorf("unknown balance reported as %v credits", snap.Remaining)
			}
		})
	}
}

func TestQuotaGuardAllowsRequestWhenPackageListFails(t *testing.T) {
	for _, status := range []int{200, 503} {
		s := workbuddy.New()
		defer s.Close()
		if err := s.Reconfigure([]byte("min_credit_threshold: 5\n")); err != nil {
			t.Fatal(err)
		}
		auth := guardTestAuth(t, "workbuddy", "packages", guardTestModels())
		h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
		h.handler = func(_, reqURL string, _ []byte) (int, []byte) {
			switch {
			case strings.HasSuffix(reqURL, summaryPath):
				return 200, []byte(`{"code":0,"data":{"IsPaidUser":false}}`)
			case strings.HasSuffix(reqURL, freePackagesPath):
				return status, []byte(`{"code":0,"data":{"Accounts":[` + bonusPackage + `],"TotalCount":1}}`)
			}
			return 200, []byte(`{"code":0,"data":{"Accounts":[],"TotalCount":0}}`)
		}
		upstream := 0
		_, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(auth, "wb/paid-model", guardChatPayload()), guardExecuteCall(h, &upstream))
		if err != nil || upstream != 1 {
			t.Errorf("package list HTTP %d: sent=%d err=%v; want the request to go through", status, upstream, err)
		}
	}
}

func TestCreditFigures(t *testing.T) {
	fetch := func(t *testing.T, replies map[string]billingReply) workbuddy.QuotaSnapshot {
		t.Helper()
		s := workbuddy.New()
		defer s.Close()
		snap, err := s.FetchAccountQuota(context.Background(), "cb", billingHost(t, "workbuddy", replies).call, "workbuddy-a", nil)
		if err != nil {
			t.Fatal(err)
		}
		return snap
	}
	list := func(packages ...string) billingReply {
		return billingReply{200, fmt.Sprintf(`{"code":0,"data":{"Accounts":[%s],"TotalCount":%d}}`, strings.Join(packages, ","), len(packages))}
	}
	group := func(total int) billingReply {
		return billingReply{200, fmt.Sprintf(`{"code":0,"data":{"IsPaidUser":false,"CreditGroups":[{"Kind":"extra","CycleTotalCapacity":"%d","CycleUsedCapacity":"0"}]}}`, total)}
	}
	t.Run("a group equal to its packages is counted once", func(t *testing.T) {
		if snap := fetch(t, map[string]billingReply{summaryPath: group(100), freePackagesPath: list(bonusPackage)}); snap.Remaining != 100 {
			t.Errorf("remaining = %v, want 100", snap.Remaining)
		}
	})
	t.Run("a different group stays separate", func(t *testing.T) {
		if snap := fetch(t, map[string]billingReply{summaryPath: group(40), freePackagesPath: list(bonusPackage)}); snap.Remaining != 140 {
			t.Errorf("remaining = %v, want 140", snap.Remaining)
		}
	})
	t.Run("only packages expiring within 7 days are expiring soon", func(t *testing.T) {
		expiring := func(at time.Time) string {
			return fmt.Sprintf(`{"PackageCode":"TCACA_code_007_nzdH5h4Nl0","CycleCapacitySizePrecise":"30","CycleCapacityRemainPrecise":"30","DeductionEndTime":%d}`, at.UnixMilli())
		}
		plan := billingReply{200, `{"code":0,"data":{"IsPaidUser":false}}`}
		for days, want := range map[int]float64{6: 30, 8: 0, 20000: 0} {
			snap := fetch(t, map[string]billingReply{summaryPath: plan, freePackagesPath: list(expiring(time.Now().AddDate(0, 0, days)))})
			if snap.ExpiringAmt != want || snap.ExpiringAt == "" {
				t.Errorf("package expiring in %d days: amount %v at %q, want %v", days, snap.ExpiringAmt, snap.ExpiringAt, want)
			}
		}
	})
	t.Run("every page of free packages is read", func(t *testing.T) {
		s := workbuddy.New()
		defer s.Close()
		h := billingHost(t, "workbuddy", nil)
		one := `{"PackageCode":"TCACA_code_007_nzdH5h4Nl0","CycleCapacitySizePrecise":"1","CycleCapacityRemainPrecise":"1"}`
		h.handler = func(_, reqURL string, body []byte) (int, []byte) {
			var req struct{ PageNumber int }
			if err := json.Unmarshal(body, &req); err != nil {
				t.Error(err)
			}
			count, total := 0, 0
			switch {
			case strings.HasSuffix(reqURL, summaryPath):
				return 200, []byte(`{"code":0,"data":{"IsPaidUser":false}}`)
			case strings.HasSuffix(reqURL, paidPackagesPath):
				count, total = 1, 1
			case req.PageNumber == 1:
				count, total = 200, 201
			case req.PageNumber == 2:
				count, total = 1, 201
			}
			packages := strings.TrimSuffix(strings.Repeat(one+",", count), ",")
			return 200, fmt.Appendf(nil, `{"code":0,"data":{"Accounts":[%s],"TotalCount":%d}}`, packages, total)
		}
		snap, err := s.FetchAccountQuota(context.Background(), "cb", h.call, "workbuddy-a", nil)
		if err != nil || snap.Remaining != 202 {
			t.Errorf("remaining = %v err=%v, want 202", snap.Remaining, err)
		}
	})
}

func TestCheckinIsClaimedOnlyWhenConfirmed(t *testing.T) {
	for body, want := range map[string]string{
		``:                                    "failed",
		`null`:                                "failed",
		`{"success":false}`:                   "failed",
		`{"code":0,"data":{"success":false}}`: "failed",
		`{}`:                                  "failed",
		`{"code":0,"data":null}`:              "claimed",
		`{"code":0,"data":{"credit":100}}`:    "claimed",
	} {
		s := workbuddy.New()
		h := billingHost(t, "workbuddy", map[string]billingReply{
			checkinStatus: {200, `{"code":0,"data":{"active":true}}`}, checkinSubmit: {200, body},
		})
		res, err := s.RunAccountCheckin(context.Background(), "cb", h.call, "workbuddy-a")
		s.Close()
		if err != nil || res.Outcome != want {
			t.Errorf("reply %q: outcome %q (%s) err=%v, want %q", body, res.Outcome, res.Message, err, want)
		}
	}
}

func TestCheckinStatusExpiresAtWorkBuddyMidnight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := workbuddy.New()
		defer s.Close()
		h := billingHost(t, "workbuddy", map[string]billingReply{checkinStatus: {200, `{"code":0,"data":{"active":true,"today_checked_in":true}}`}})
		if _, err := s.RunAccountCheckin(context.Background(), "cb", h.call, "workbuddy-a"); err != nil {
			t.Fatal(err)
		}
		status := func() *workbuddy.DailyActionResult {
			var dash workbuddy.DashboardResponse
			if err := manage(s, h.call, http.MethodGet, "/dashboard", "", &dash); err != nil {
				t.Fatal(err)
			}
			return dash.Accounts[0].DailyStatus
		}
		// The virtual clock starts at 2000-01-01 08:00 UTC+8.
		time.Sleep(16*time.Hour - time.Second)
		if status() == nil {
			t.Error("status dropped before 00:00 UTC+8")
		}
		time.Sleep(time.Second)
		if got := status(); got != nil {
			t.Errorf("yesterday's status is still shown after 00:00 UTC+8: %+v", got)
		}
	})
}

func TestSiteBatchReportsUnreadableCredential(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	h := billingHost(t, "workbuddy", nil)
	h.callOverride = func(method string) ([]byte, error, bool) {
		return nil, errHostGetFailed, method == "host.auth.get"
	}
	var reply struct{ Results []workbuddy.DailyActionResult }
	if err := manage(s, h.call, http.MethodPost, "/checkin", `{"site":"workbuddy"}`, &reply); err != nil {
		t.Fatal(err)
	}
	if len(reply.Results) != 1 || reply.Results[0].Outcome != "failed" {
		t.Errorf("results = %+v, want one failure", reply.Results)
	}
}

func scheduledDay(t *testing.T, handler func(url string, probes, submissions int) (int, string), before func(*workbuddy.Service, *fakeHostHarness)) (probes, submissions int, summary string) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		s := workbuddy.New()
		defer s.Close()
		h := newFakeHostHarness(t, []workbuddy.AuthData{parsedIdentity(t, "workbuddy", "")})
		h.handler = func(_, reqURL string, _ []byte) (int, []byte) {
			switch {
			case strings.HasSuffix(reqURL, checkinStatus):
				probes++
			case strings.HasSuffix(reqURL, checkinSubmit):
				submissions++
			default:
				return 404, []byte(`{}`)
			}
			status, body := handler(reqURL, probes, submissions)
			return status, []byte(body)
		}
		if before != nil {
			before(s, h)
		}
		s.EnsureScheduler(h.call)
		// The virtual clock starts at 2000-01-01 08:00 UTC+8, inside the
		// default window on hosts near UTC+8; run to the end of that day.
		time.Sleep(16*time.Hour - time.Second)
		synctest.Wait()
		summary = s.SchedulerSnapshot().LastRunSummary
	})
	return probes, submissions, summary
}

func useUTC8(t *testing.T) {
	old := time.Local
	time.Local = time.FixedZone("UTC+8", 8*3600)
	t.Cleanup(func() { time.Local = old })
}

func TestScheduledCheckinRetriesWhenNothingWasSent(t *testing.T) {
	useUTC8(t)
	probes, submissions, summary := scheduledDay(t, func(url string, probes, _ int) (int, string) {
		if strings.HasSuffix(url, checkinStatus) && probes == 1 {
			return 503, `{}`
		}
		return 200, `{"code":0,"data":{"active":true,"credit":100}}`
	}, nil)
	if probes != 2 || submissions != 1 || !strings.Contains(summary, "New check-ins: 1") || !strings.Contains(summary, "Failed: 0") {
		t.Errorf("one failed status check: %d probes, %d submissions, %q", probes, submissions, summary)
	}
	probes, submissions, summary = scheduledDay(t, func(string, int, int) (int, string) { return 503, `{}` }, nil)
	if probes < 2 || probes > 4 || submissions != 0 || !strings.Contains(summary, "Failed: 1") {
		t.Errorf("permanent failure: %d probes, %d submissions, %q; want 2 to 4 probes", probes, submissions, summary)
	}
}

func unclearSubmission(url string, _, _ int) (int, string) {
	if strings.HasSuffix(url, checkinSubmit) {
		return 503, `{}`
	}
	return 200, `{"code":0,"data":{"active":true}}`
}

func TestScheduledCheckinDoesNotFollowUnclearManualOne(t *testing.T) {
	useUTC8(t)
	manual := 0
	_, submissions, _ := scheduledDay(t, unclearSubmission, func(s *workbuddy.Service, h *fakeHostHarness) {
		if res, err := s.RunAccountCheckin(context.Background(), "manual", h.call, "workbuddy-a"); err != nil || res.Outcome != "failed" {
			t.Fatalf("manual check-in: %+v %v", res, err)
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, req := range h.requests {
			if strings.HasSuffix(req.URL, checkinSubmit) {
				manual++
			}
		}
	})
	if submissions != manual {
		t.Errorf("%d submissions in total, %d of them manual; the scheduler must not add one", submissions, manual)
	}
}

func TestUnclearSubmissionIsNotRepeatedAfterRestart(t *testing.T) {
	useUTC8(t)
	path := filepath.Join(t.TempDir(), "scheduler.json")
	t.Setenv(workbuddy.SchedulerStatePathEnv, path)
	// A file from v0.2.3 has no record of submissions.
	if err := os.WriteFile(path, []byte(`{"version":1,"last_run_at":"1999-12-31T01:00:00Z","last_run_summary":"old"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, submissions, _ := scheduledDay(t, unclearSubmission, nil); submissions != 1 {
		t.Fatalf("first run: %d submissions, want 1", submissions)
	}
	// Each virtual clock starts on the same day, so this is a restart that day.
	if _, submissions, _ := scheduledDay(t, unclearSubmission, nil); submissions != 0 {
		t.Errorf("after a restart on the same day: %d more submissions, want 0", submissions)
	}
	if err := os.WriteFile(path, []byte(`{"version":1,`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, submissions, _ := scheduledDay(t, unclearSubmission, nil); submissions != 0 {
		t.Errorf("with an unreadable record: %d submissions, want 0 that day", submissions)
	}
}

func TestUsageCountsTheSameTokensForEveryClient(t *testing.T) {
	for _, native := range []string{"openai", "claude"} {
		for _, target := range []string{"openai", "openai-response", "claude", "gemini"} {
			for _, streaming := range []bool{false, true} {
				s := workbuddy.New()
				auth := parsedIdentity(t, "workbuddy", "")
				model := map[string]string{"openai": "wb/common", "claude": "wb/claude-sonnet-5.5"}[native]
				req := map[string]any{"AuthID": auth.ID, "AuthProvider": auth.Provider, "StorageJSON": auth.StorageJSON, "Model": model, "Format": target, "SourceFormat": target, "Payload": []byte(translationRequests[target]), "OriginalRequest": []byte(translationRequests[target]), "Stream": streaming, "host_callback_id": "response-callback", "stream_id": "response-downstream"}
				executeTranslation(t, s, req, translationUpstream(native, "Hello"), streaming)
				var stats workbuddy.UsageStatisticsResponse
				if err := manage(s, newFakeHostHarness(t, nil).call, http.MethodGet, "/usage", "", &stats); err != nil {
					t.Fatal(err)
				}
				s.Close()
				if o := stats.Overview; o.TotalInputTokens != 12 || o.TotalOutputTokens != 11 || o.TotalTokens != 23 {
					t.Errorf("%s model, %s client, stream=%v: %d + %d = %d tokens, want 12 + 11 = 23", native, target, streaming, o.TotalInputTokens, o.TotalOutputTokens, o.TotalTokens)
				}
			}
		}
	}
}

func TestUsageCountsFailedRequestsAndKeepsPastRates(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	models := guardTestModels()
	auth := guardTestAuth(t, "workbuddy", "rates", models)
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	status := 200
	upstream := 0
	inner := guardExecuteCall(h, &upstream)
	call := func(method string, raw []byte) ([]byte, error) {
		if method == "host.http.do_stream" {
			switch status {
			case 0:
				return nil, errors.New("connection refused")
			case 500:
				return []byte(`{"ok":true,"result":{"status_code":500,"stream_id":"failed"}}`), nil
			}
		}
		return inner(method, raw)
	}
	for _, status = range []int{200, 500, 0} {
		_, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(auth, "wb/paid-model", guardChatPayload()), call)
		if (err == nil) != (status == 200) {
			t.Fatalf("upstream status %d: err=%v", status, err)
		}
	}
	check := func(when string) {
		t.Helper()
		var stats workbuddy.UsageStatisticsResponse
		if err := manage(s, h.call, http.MethodGet, "/usage", "", &stats); err != nil {
			t.Fatal(err)
		}
		o := stats.Overview
		if o.TotalRequests != 3 || o.SuccessRequests != 1 || o.ErrorRequests != 2 {
			t.Errorf("%s: total=%d success=%d error=%d, want 3, 1, 2", when, o.TotalRequests, o.SuccessRequests, o.ErrorRequests)
		}
		if math.Abs(o.EstimatedCredits-2) > 1e-9 || len(stats.Accounts) != 1 || stats.Accounts[0].EstimatedCredits != 2 {
			t.Errorf("%s: estimated credits total=%v accounts=%+v, want 2 and 2", when, o.EstimatedCredits, stats.Accounts)
		}
	}
	check("at x2")
	snapshot := h.authMap["workbuddy-a"]["json"].(map[string]any)["model_snapshot"].(map[string]any)
	snapshot["models"].([]any)[0].(map[string]any)["credit_rate"] = 5
	check("after the rate rose to x5")
	snapshot["models"].([]any)[0].(map[string]any)["credit_rate"] = 0
	snapshot["models"].([]any)[0].(map[string]any)["free"] = true
	check("after the model became free")
}

func TestUsageHistoryFileFailures(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	t.Setenv(workbuddy.UsagePathEnv, path)
	auth := parsedIdentity(t, "workbuddy", "")
	send := func(s *workbuddy.Service) {
		executeRequestProtocol(t, s, requestProtocolInput(auth, "wb/common", guardChatPayload()))
	}
	requests := func(s *workbuddy.Service) int64 {
		var stats workbuddy.UsageStatisticsResponse
		if err := manage(s, newFakeHostHarness(t, nil).call, http.MethodGet, "/usage", "", &stats); err != nil {
			t.Fatal(err)
		}
		return stats.Overview.TotalRequests
	}

	// A damaged file is kept next to the new history.
	const damaged = `{"v":1,"seq":9,"ms":[`
	if err := os.WriteFile(path, []byte(damaged), 0o600); err != nil {
		t.Fatal(err)
	}
	s := workbuddy.New()
	defer s.Close()
	send(s)
	kept := false
	matches, err := filepath.Glob(path + "*")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range matches {
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		kept = kept || string(raw) == damaged
	}
	if !kept || requests(s) != 1 {
		t.Errorf("damaged history kept=%v, new requests=%d", kept, requests(s))
	}

	// A reset that cannot be saved is an error and clears nothing.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(path, "in-the-way"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := manage(s, newFakeHostHarness(t, nil).call, http.MethodPost, "/usage/reset", `{}`, nil); err == nil || requests(s) != 1 {
		t.Errorf("unsaved reset: err=%v, requests left=%d", err, requests(s))
	}
}

func TestParallelRequestsAllReachUsageFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	t.Setenv(workbuddy.UsagePathEnv, path)
	auth := parsedIdentity(t, "workbuddy", "")
	for round := range 200 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		s := workbuddy.New()
		var wg sync.WaitGroup
		for range 16 {
			host := requestProtocolHost(t, func(httpRequest) {})
			wg.Go(func() {
				if _, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(auth, "wb/common", guardChatPayload()), host); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		s.Close()
		restarted := workbuddy.New()
		var stats workbuddy.UsageStatisticsResponse
		err := manage(restarted, newFakeHostHarness(t, nil).call, http.MethodGet, "/usage", "", &stats)
		restarted.Close()
		if err != nil || stats.Overview.TotalRequests != 16 {
			t.Fatalf("round %d: %d of 16 requests survived a restart, err=%v", round, stats.Overview.TotalRequests, err)
		}
	}
}

func TestEmptyConfigFileLeavesHostConfiguration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	t.Setenv(workbuddy.ConfigPathEnv, path)
	for _, content := range []string{"", " \n", "null"} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		s := workbuddy.New()
		err := s.Reconfigure([]byte("block_paid_after_free: true\nmin_credit_threshold: 50\nauto_checkin_enabled: false\n"))
		cfg := s.Config()
		s.Close()
		if err != nil || !cfg.BlockPaidAfterFree || cfg.MinCreditThreshold != 50 || cfg.AutoCheckinEnabled {
			t.Errorf("file %q replaced the host configuration: %+v err=%v", content, cfg, err)
		}
	}
}

func TestAllowPaidReportsPartialFailure(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	if err := s.Reconfigure([]byte("block_paid_after_free: true\n")); err != nil {
		t.Fatal(err)
	}
	h := newFakeHostHarness(t, []workbuddy.AuthData{parsedIdentity(t, "workbuddy", ""), parsedIdentity(t, "workbuddy", "team")})
	catalog := freeGuardCatalogDirectFree
	setFreeGuardCatalog(h, &catalog)
	for _, catalog = range []string{freeGuardCatalogDirectFree, freeGuardCatalogDirectPaid} {
		for _, index := range []string{"workbuddy-a", "workbuddy-b"} {
			if err := manage(s, h.call, http.MethodGet, "/models?refresh=1&auth_index="+index, "", nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	saves := 0
	h.callOverride = func(method string) ([]byte, error, bool) {
		if method == "host.auth.save" {
			saves++
			return nil, errors.New("disk full"), saves == 2
		}
		return nil, nil, false
	}
	if err := manage(s, h.call, http.MethodPost, "/models/allow-paid", `{"model":"hy4flash"}`, nil); err == nil || saves != 2 {
		t.Errorf("one of two saves failed, but the reply was success (saves=%d)", saves)
	}
	if err := manage(s, h.call, http.MethodPost, "/models/allow-paid", `{"model":"hy4flash"}`, nil); err != nil {
		t.Errorf("retry after the failure: %v", err)
	}
}
