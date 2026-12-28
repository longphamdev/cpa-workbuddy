package workbuddy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// SchedulerStatePathEnv overrides the standalone scheduler state file path.
const SchedulerStatePathEnv = "CPA_WORKBUDDY_SCHEDULER_PATH"

type schedulerStateFile struct {
	Version        int        `json:"version"`
	LastRunAt      *time.Time `json:"last_run_at,omitempty"`
	LastRunSummary string     `json:"last_run_summary,omitempty"`
	// Submissions maps an account ID to the last WorkBuddy day (UTC+8) on which
	// a check-in was sent for it. v0.2.3 ignores this field.
	Submissions map[string]string `json:"submissions,omitempty"`
}

// allAccounts blocks every account for a day whose submissions are unknown.
const allAccounts = "*"

var errAlreadySubmitted = errors.New("a check-in may already have been sent today and its result is unknown, so it was not sent again")

// DefaultSchedulerStatePath returns the standalone JSON scheduler state file path.
func DefaultSchedulerStatePath() string {
	if override := strings.TrimSpace(os.Getenv(SchedulerStatePathEnv)); override != "" {
		return override
	}
	if testing.Testing() {
		return ""
	}
	return filepath.Join("data", "cpa-workbuddy", "scheduler.json")
}

func loadSchedulerState(path string) (schedulerStateFile, bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return schedulerStateFile{}, false, nil
		}
		return schedulerStateFile{}, false, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return schedulerStateFile{}, false, nil
	}
	var state schedulerStateFile
	if err := json.Unmarshal(raw, &state); err != nil {
		return schedulerStateFile{}, false, err
	}
	return state, true, nil
}

func saveSchedulerState(path string, state schedulerStateFile) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".scheduler-*.json.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	// A sent check-in must still be on record after a crash.
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// recordSchedulerLastRun updates the last-run snapshot and persists it.
// A zero at keeps the existing last-run timestamp.
func (s *Service) recordSchedulerLastRun(at time.Time, summary string) error {
	s.schedMu.Lock()
	if !at.IsZero() {
		t := at.UTC()
		s.schedState.LastRunAt = &t
	}
	s.schedState.LastRunSummary = summary
	s.schedMu.Unlock()
	return s.persistSchedulerState()
}

// reserveSubmission records that a check-in is about to be sent. An automatic
// check-in is refused if one was already sent for the account on the same
// WorkBuddy day, or if the record cannot be saved: without it a restart could
// send a second one. A manual check-in always goes ahead. first reports whether
// this is the account's first submission of the day.
func (s *Service) reserveSubmission(authID string, automatic bool) (first bool, err error) {
	day := workBuddyDay(time.Now())
	s.schedMu.Lock()
	first = s.submissions[authID] != day
	if automatic && (!first || s.submissions[allAccounts] == day) {
		s.schedMu.Unlock()
		return false, errAlreadySubmitted
	}
	maps.DeleteFunc(s.submissions, func(_, sent string) bool { return sent < day })
	if s.submissions == nil {
		s.submissions = make(map[string]string)
	}
	s.submissions[authID] = day
	s.schedMu.Unlock()
	if err := s.persistSchedulerState(); err != nil {
		if automatic {
			s.forgetSubmission(authID)
		}
		return first, fmt.Errorf("cannot record the check-in in the scheduler state file: %w", err)
	}
	return first, nil
}

func (s *Service) forgetSubmission(authID string) {
	s.schedMu.Lock()
	defer s.schedMu.Unlock()
	delete(s.submissions, authID)
}

// releaseSubmission drops a reservation after WorkBuddy explicitly refused the check-in.
func (s *Service) releaseSubmission(authID string) error {
	s.forgetSubmission(authID)
	return s.persistSchedulerState()
}

// persistSchedulerState saves one snapshot at a time, so an older snapshot can
// never replace a newer one.
func (s *Service) persistSchedulerState() error {
	s.schedSaveMu.Lock()
	defer s.schedSaveMu.Unlock()
	s.schedMu.Lock()
	state := schedulerStateFile{
		Version: 1, LastRunSummary: s.schedState.LastRunSummary, Submissions: maps.Clone(s.submissions),
	}
	if s.schedState.LastRunAt != nil {
		t := *s.schedState.LastRunAt
		state.LastRunAt = &t
	}
	path := s.schedPath
	s.schedMu.Unlock()
	if path == "" {
		return nil
	}
	return saveSchedulerState(path, state)
}
