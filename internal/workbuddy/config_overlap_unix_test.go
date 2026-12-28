//go:build unix

package workbuddy_test

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"cpa-workbuddy/internal/workbuddy"
)

// A named pipe holds Reconfigure in the middle of reading the old settings
// while the panel saves new ones.
func TestPanelSaveSurvivesOverlappingReconfigure(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := s.SetConfigPath(path); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Skipf("named pipes are unavailable: %v", err)
	}
	reloaded := make(chan error, 1)
	go func() { reloaded <- s.Reconfigure(nil) }()
	pipe, err := os.OpenFile(path, os.O_WRONLY, 0) // returns once Reconfigure reads
	if err != nil {
		t.Fatal(err)
	}
	want := workbuddy.DefaultPluginConfig()
	want.MinCreditThreshold = 50
	saved := make(chan error, 1)
	go func() { saved <- s.UpdateConfig(want) }()
	// Without a common lock the save finishes here. With it, the save waits.
	finished := false
	select {
	case err = <-saved:
		finished = true
	case <-time.After(500 * time.Millisecond):
	}
	if _, writeErr := pipe.WriteString(`{"min_credit_threshold":1}`); writeErr != nil {
		t.Fatal(writeErr)
	}
	if closeErr := pipe.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err := <-reloaded; err != nil {
		t.Fatal(err)
	}
	if !finished {
		err = <-saved
	}
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Config().MinCreditThreshold; got != 50 {
		t.Errorf("running threshold = %v after saving 50", got)
	}
}
