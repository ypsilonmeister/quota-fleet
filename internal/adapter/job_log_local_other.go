//go:build !linux

package adapter

import "context"

func readLocalJobLog(context.Context, string, []string, int) (JobLogChunk, error, bool) {
	return JobLogChunk{}, nil, false
}
