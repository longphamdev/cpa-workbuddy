package workbuddy

import (
	"testing"
	"time"
)

func TestScheduledAccountSlotsSpreadAcrossWindow(t *testing.T) {
	start := time.Date(2026, 11, 29, 6, 0, 0, 0, time.UTC)
	end := start.Add(6 * time.Hour)
	entries := []hostAuthEntry{
		{AuthIndex: "a"}, {AuthIndex: "b"}, {AuthIndex: "c"},
		{AuthIndex: "a"}, {AuthIndex: "off", Disabled: true}, {},
	}
	draws := []bool{false, true, false, true, false}
	for _, highFirst := range []bool{false, true} {
		calls := 0
		slots := planScheduledAccounts(entries, start, end, func(lo, hi int64) int64 {
			high := draws[calls%len(draws)] != highFirst
			calls++
			if high {
				return hi
			}
			return lo
		})
		if len(slots) != 3 {
			t.Fatalf("want three eligible unique slots, got %+v", slots)
		}
		seen := map[string]bool{}
		for i, slot := range slots {
			idx := slot.entry.AuthIndex
			if (idx != "a" && idx != "b" && idx != "c") || seen[idx] {
				t.Fatalf("unexpected or duplicate account in slots: %+v", slots)
			}
			seen[idx] = true
			lo := start.Add(time.Duration(i)*2*time.Hour + 30*time.Minute)
			hi := lo.Add(time.Hour)
			if slot.at.Before(lo) || slot.at.After(hi) {
				t.Errorf("slot %d at %v, want [%v, %v]", i, slot.at, lo, hi)
			}
			if i > 0 && slot.at.Sub(slots[i-1].at) < time.Hour {
				t.Errorf("slots %d and %d are less than an hour apart: %+v", i-1, i, slots)
			}
		}
	}
}

func TestSingleAccountCanUseBothWindowBounds(t *testing.T) {
	start := time.Date(2026, 11, 29, 6, 0, 0, 0, time.UTC)
	end := start.Add(6 * time.Hour)
	for _, high := range []bool{false, true} {
		want := start
		if high {
			want = end
		}
		slots := planScheduledAccounts([]hostAuthEntry{{AuthIndex: "a"}}, start, end, func(lo, hi int64) int64 {
			if high {
				return hi
			}
			return lo
		})
		if len(slots) != 1 || !slots[0].at.Equal(want) {
			t.Errorf("want single slot at %v, got %+v", want, slots)
		}
	}
}

func TestNextDailyWindowStaysInsideOneWorkBuddyDay(t *testing.T) {
	loc := time.FixedZone("UTC+8", 8*3600)
	now := time.Date(2026, 11, 29, 0, 30, 0, 0, loc)
	for _, tc := range []struct {
		anchor, finished, wantDay string
		wantStart, wantEnd        time.Time
	}{
		{"23:00", "", "2026-11-29", now.Add(19*time.Hour + 30*time.Minute), now.Add(23*time.Hour + 25*time.Minute)},
		{"23:00", "2026-11-29", "2026-11-30", now.Add(43*time.Hour + 30*time.Minute), now.Add(47*time.Hour + 25*time.Minute)},
		{"00:00", "", "2026-11-29", now.Add(-25 * time.Minute), now.Add(2*time.Hour + 30*time.Minute)},
	} {
		w := nextDailyWindow(now, tc.anchor, tc.finished)
		if w.day != tc.wantDay || !w.start.Equal(tc.wantStart) || !w.end.Equal(tc.wantEnd) {
			t.Errorf("anchor %s, finished %q: got %+v; want %s [%v, %v]", tc.anchor, tc.finished, w, tc.wantDay, tc.wantStart, tc.wantEnd)
		}
	}
	// A DST transition must not shift the next day's 09:00 anchor.
	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	now = time.Date(2026, 3, 7, 15, 0, 0, 0, newYork)
	w := nextDailyWindow(now, "09:00", "")
	want := time.Date(2026, 3, 8, 6, 0, 0, 0, newYork)
	if !w.start.Equal(want) || !w.end.Equal(want.Add(5*time.Hour+55*time.Minute)) {
		t.Errorf("DST rollover: got %+v, want a window from %v to 23:55 UTC+8", w, want)
	}
}

func TestEveryWorkBuddyDayGetsOneWindow(t *testing.T) {
	for _, zone := range []string{"Asia/Ho_Chi_Minh", "Asia/Shanghai", "Asia/Kolkata", "UTC", "Europe/Berlin", "America/New_York", "America/Los_Angeles", "Pacific/Auckland", "Pacific/Kiritimati", "Australia/Lord_Howe"} {
		loc, err := time.LoadLocation(zone)
		if err != nil {
			t.Fatal(err)
		}
		for _, anchor := range []string{"00:00", "01:30", "02:30", "09:00", "11:00", "12:00", "17:00", "22:00", "23:00", "23:59"} {
			day := time.Date(2026, 1, 1, 0, 0, 0, 0, beijingLocation)
			now, completed := day.In(loc), "2025-12-31"
			for range 400 {
				w := nextDailyWindow(now, anchor, completed)
				if w.day != day.Format(time.DateOnly) || w.start.Before(day.Add(5*time.Minute)) || w.end.After(day.Add(24*time.Hour-5*time.Minute)) || w.end.Sub(w.start) < 90*time.Minute {
					t.Fatalf("%s %s: got %+v, want a window inside %v (UTC+8)", zone, anchor, w, day)
				}
				completed, now, day = w.day, w.end, day.AddDate(0, 0, 1)
			}
		}
	}
	// The default schedule on a UTC+7 host is unchanged: 06:00 to 12:00.
	host := time.FixedZone("UTC+7", 7*3600)
	w := nextDailyWindow(time.Date(2026, 12, 28, 1, 0, 0, 0, host), "09:00", "")
	if !w.start.Equal(time.Date(2026, 12, 28, 6, 0, 0, 0, host)) || !w.end.Equal(time.Date(2026, 12, 28, 12, 0, 0, 0, host)) {
		t.Errorf("UTC+7 default window: %+v", w)
	}
}
