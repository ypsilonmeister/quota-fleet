//go:build !qftest

package adapter

import "context"

// pauseBeforeDetach is a test hook of the qftest build: see pause_qftest.go.
func pauseBeforeDetach(context.Context) {}
