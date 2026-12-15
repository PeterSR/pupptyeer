//go:build !windows

package ptysession

import (
	"context"
	"testing"
	"time"
)

// A program a signal killed exits 128+N, as a shell reports it, not -1.
func TestExitCodeOfASignalDeath(t *testing.T) {
	s, err := Start(Config{Command: "sh", Args: []string{"-c", "kill -TERM $$"}})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	code, err := s.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if code != 143 {
		t.Fatalf("exit code = %d, want 143", code)
	}
}
