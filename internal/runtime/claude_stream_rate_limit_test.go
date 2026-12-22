package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// A limit reported through claude's stream-json is classified as the same text output was.
func TestClaudeStreamRateLimitMatchesText(t *testing.T) {
	line := func(fields map[string]any) string {
		fields["session_id"] = "s1"
		b, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		return string(b) + "\n"
	}
	collect := func(log string) adapter.Evidence {
		fake := adapter.NewFakeTransport()
		fake.OnContains("tail -n", adapter.CommandResult{Stdout: log}, nil)
		a := adapter.NewSSHAdapter(&config.Config{Hosts: map[string]config.HostConfig{
			"h": {Transport: "ssh", OS: "linux", WorkdirRoot: "/w"},
		}}, adapter.SSHAdapterOptions{Transport: fake})
		ev, err := a.CollectEvidence(context.Background(), &store.Job{ID: 1, Agent: "claude", Host: "h", Workdir: "/w"})
		if err != nil {
			t.Fatal(err)
		}
		return ev
	}
	noise := line(map[string]any{"type": "rate_limit_event"}) + line(map[string]any{"type": "user",
		"message": map[string]any{"content": []map[string]any{{"type": "tool_result", "content": "API Error: 429 session limit"}}}})
	now := time.Now()
	classify := func(ev adapter.Evidence) rateLimitMatch {
		return classifyRateLimit("claude", config.AgentConfig{}, adapter.RunState{ExitCode: 1}, ev, false, "", now, nil)
	}
	for _, tc := range []struct {
		text    string
		limited bool
	}{
		{"You've hit your session limit · resets 3pm (Asia/Tokyo)", true},
		{"API Error: 429 too many", true},
		{"API Error: Request rejected (429) · This request would exceed your rate limit.", false},
		{"something else failed", false},
	} {
		text := classify(collect(tc.text + "\n"))
		stream := classify(collect(noise + line(map[string]any{"type": "result", "is_error": true, "result": tc.text})))
		if stream.Pattern != text.Pattern || fmt.Sprint(stream.RetryAfter) != fmt.Sprint(text.RetryAfter) || (stream.Pattern != "") != tc.limited {
			t.Errorf("%q: text %+v, stream %+v", tc.text, text, stream)
		}
	}
}
