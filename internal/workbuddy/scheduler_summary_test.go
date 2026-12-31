package workbuddy

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestSummarizeDailyResultsReportsProgressAndAllOutcomes(t *testing.T) {
	results := func(outcomes ...string) []DailyActionResult {
		out := make([]DailyActionResult, 0, len(outcomes))
		for _, outcome := range outcomes {
			out = append(out, DailyActionResult{Outcome: outcome})
		}
		return out
	}
	for _, tc := range []struct {
		name     string
		results  []DailyActionResult
		progress schedulerSummaryProgress
		want     []string
	}{
		{
			name:     "window in progress shows processed and pending totals",
			results:  results("claimed", "claimed", "claimed"),
			progress: schedulerSummaryProgress{total: 6, pending: 3},
			want:     []string{"Window open", "Processed 3/6", "New check-ins: 3", "Already checked in: 0", "Failed: 0", "Pending: 3"},
		},
		{
			name:     "finished window accounts for every outcome",
			results:  results("claimed", "done", "failed", "inactive", "ineligible", "pending"),
			progress: schedulerSummaryProgress{total: 6},
			want:     []string{"Accounts: 6", "New check-ins: 1", "Already checked in: 1", "Failed: 1", "Inactive: 1", "Ineligible: 1", "Not checked in: 1"},
		},
		{
			name:     "skipped accounts are counted apart from results",
			results:  results("claimed"),
			progress: schedulerSummaryProgress{total: 3, pending: 1},
			want:     []string{"Processed 2/3", "New check-ins: 1", "Skipped: 1", "Pending: 1"},
		},
		{
			name:     "missed accounts are counted at window close",
			results:  results("claimed", "done"),
			progress: schedulerSummaryProgress{total: 4, missed: 2},
			want:     []string{"Accounts: 4", "New check-ins: 1", "Already checked in: 1", "Missed: 2"},
		},
		{
			name:     "window with no executed accounts is explicit",
			results:  nil,
			progress: schedulerSummaryProgress{total: 3, missed: 3},
			want:     []string{"Window closed", "Accounts: 3; none processed"},
		},
		{
			name:     "no accounts",
			results:  nil,
			progress: schedulerSummaryProgress{},
			want:     []string{"No accounts available"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := summarizeDailyResults(tc.results, nil, tc.progress)
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("summary %q does not contain %q", got, want)
				}
			}
		})
	}
	if got := summarizeDailyResults(nil, errors.New("probe failed"), schedulerSummaryProgress{}); !strings.Contains(got, "Run failed: probe failed") {
		t.Errorf("error summary: %q", got)
	}
	if got := summarizeDailyResults(results("claimed"), errors.New("probe failed"), schedulerSummaryProgress{total: 1}); !strings.Contains(got, "New check-ins: 1") || !strings.Contains(got, "Last account check failed: probe failed") {
		t.Errorf("partial error summary: %q", got)
	}
}

func TestExpiredWindowDoesNotReportNoAccounts(t *testing.T) {
	s := New()
	defer s.Close()
	s.bindHostCall(func(method string, raw []byte) ([]byte, error) {
		return []byte(`{"ok":true,"result":{"files":[{"id":"a","auth_index":"1","name":"a.json","provider":"workbuddy"}]}}`), nil
	})
	now := time.Now()
	window := dailyWindow{day: "2026-12-31", start: now.Add(-6 * time.Hour), end: now.Add(-time.Second)}
	if !s.runScheduledWindow(window, s.Config(), map[string]string{}, new(time.Time)) {
		t.Fatal("expired window should be treated as finished")
	}
	if st := s.SchedulerSnapshot(); st.LastRunSummary != "" {
		t.Fatalf("expired window overwrote last run summary: %q", st.LastRunSummary)
	}
}
