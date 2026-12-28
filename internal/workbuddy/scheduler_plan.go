package workbuddy

import "time"

// dailyWindowMargin keeps check-ins away from 00:00 UTC+8, so a small clock
// difference with WorkBuddy cannot move one into the neighbouring day.
const dailyWindowMargin = 5 * time.Minute

type dailyWindow struct {
	day        string // WorkBuddy day (UTC+8)
	start, end time.Time
}

func workBuddyDay(t time.Time) string {
	return t.In(beijingLocation).Format(time.DateOnly)
}

// nextDailyWindow returns the next open or upcoming check-in window after
// completedDay. There is exactly one window per WorkBuddy day, whatever the
// host time zone: the host-local anchor +/-3 hours, cut off where it would
// reach into the previous or next WorkBuddy day.
func nextDailyWindow(now time.Time, anchor, completedDay string) dailyWindow {
	hour, minute, err := parseClockHHMM(anchor)
	if err != nil {
		hour, minute = 9, 0
	}
	local := now.In(beijingLocation)
	midnight := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, beijingLocation)
	for {
		window := dailyWindowOn(midnight, hour, minute, now.Location())
		if window.day > completedDay && window.end.After(now) {
			return window
		}
		midnight = midnight.AddDate(0, 0, 1)
	}
}

func dailyWindowOn(midnight time.Time, hour, minute int, host *time.Location) dailyWindow {
	next := midnight.AddDate(0, 0, 1)
	// Build the anchor from host calendar dates so DST does not shift it. A DST
	// change can leave a WorkBuddy day with two anchors or none, so take the
	// first one inside the day, or else the closest.
	first := midnight.In(host)
	var base time.Time
	var distance time.Duration
	for offset := -1; offset <= 2; offset++ {
		candidate := time.Date(first.Year(), first.Month(), first.Day()+offset, hour, minute, 0, 0, host)
		away := max(midnight.Sub(candidate), candidate.Sub(next)+1, 0)
		if base.IsZero() || away < distance {
			base, distance = candidate, away
		}
	}
	jitter := AutoCheckinJitter * time.Second
	return dailyWindow{
		day:   workBuddyDay(midnight),
		start: maxTime(base.Add(-jitter), midnight.Add(dailyWindowMargin)),
		end:   earliestTime(base.Add(jitter), next.Add(-dailyWindowMargin)),
	}
}

const maxScheduledRetries = 3

// scheduledRetryDelay spaces out retries of a check-in that was never sent.
// It returns 0 when the window or the retry limit leaves no room for another.
func scheduledRetryDelay(retries int, remaining time.Duration) time.Duration {
	if retries >= maxScheduledRetries {
		return 0
	}
	delay := min([maxScheduledRetries]time.Duration{15 * time.Minute, 45 * time.Minute, 90 * time.Minute}[retries], remaining/2)
	if delay < time.Minute {
		return 0
	}
	return delay
}

type scheduledAccount struct {
	entry hostAuthEntry
	at    time.Time
}

func planScheduledAccounts(entries []hostAuthEntry, start, end time.Time, draw func(lo, hi int64) int64) []scheduledAccount {
	if end.Before(start) {
		return nil
	}
	slots := make([]scheduledAccount, 0, len(entries))
	seen := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		if entry.Disabled || entry.AuthIndex == "" {
			continue
		}
		if _, ok := seen[entry.AuthIndex]; ok {
			continue
		}
		seen[entry.AuthIndex] = struct{}{}
		slots = append(slots, scheduledAccount{entry: entry})
	}
	if len(slots) == 0 {
		return nil
	}
	span := end.Sub(start)
	if len(slots) == 1 {
		slots[0].at = start.Add(time.Duration(draw(0, int64(span))))
		return slots
	}
	// Shuffle the assignment so no account is always early or late. Draw
	// independently in each slot's middle half, leaving a guard band of
	// at least half a slot between adjacent accounts.
	for i := len(slots) - 1; i > 0; i-- {
		j := int(draw(0, int64(i)))
		slots[i], slots[j] = slots[j], slots[i]
	}
	width := span / time.Duration(len(slots))
	for i := range slots {
		lo := time.Duration(i) * width
		hi := lo + width
		if i == len(slots)-1 {
			hi = span
		}
		margin := (hi - lo) / 4
		slots[i].at = start.Add(time.Duration(draw(int64(lo+margin), int64(hi-margin))))
	}
	return slots
}
