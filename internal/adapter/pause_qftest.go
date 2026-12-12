//go:build qftest

package adapter

import (
	"context"
	"os"
	"time"
)

// pauseBeforeDetach holds the launcher between the recorded launch intent and the detach for
// as long as the file named by QF_TEST_PAUSE_BEFORE_DETACH exists (VM scenario V8: a launcher
// that wakes up after the fleet revoked its attempt). Only the qftest build has it.
func pauseBeforeDetach(ctx context.Context) {
	path := os.Getenv("QF_TEST_PAUSE_BEFORE_DETACH")
	if path == "" {
		return
	}
	for {
		if _, err := os.Stat(path); err != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(200 * time.Millisecond):
		}
	}
}
