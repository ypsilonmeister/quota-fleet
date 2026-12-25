package config

import (
	"path/filepath"
	"testing"
	"time"
)

func TestArtifactsConfigDefaults(t *testing.T) {
	cfg, err := Parse([]byte("instance_id: test-inst\n"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if got := cfg.Artifacts.EffectiveMode(); got != ArtifactModeEnforce {
		t.Fatalf("mode = %q, want %q", got, ArtifactModeEnforce)
	}
	if got := cfg.Artifacts.EffectiveCompressAfter(); got != 168*time.Hour {
		t.Fatalf("compress_after = %s, want 168h", got)
	}
	if got := cfg.Artifacts.EffectiveKeepCompleted(); got != 336*time.Hour {
		t.Fatalf("keep_completed = %s, want 336h", got)
	}
	if got := cfg.Artifacts.EffectiveKeepFailed(); got != 720*time.Hour {
		t.Fatalf("keep_failed = %s, want 720h", got)
	}
	if got := cfg.Artifacts.EffectiveSweepInterval(); got != 6*time.Hour {
		t.Fatalf("sweep_interval = %s, want 6h", got)
	}
}

func TestArtifactsConfigKeepFailedFollowsKeepCompleted(t *testing.T) {
	cfg, err := Parse([]byte("instance_id: test-inst\nartifacts:\n  keep_completed: 1000h\n"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if got := cfg.Artifacts.EffectiveKeepFailed(); got != 1000*time.Hour {
		t.Fatalf("keep_failed = %s, want 1000h", got)
	}
}

func TestArtifactsConfigCompressDisabled(t *testing.T) {
	for _, raw := range []string{"0", "0s"} {
		cfg, err := Parse([]byte("instance_id: test-inst\nartifacts:\n  compress_after: \"" + raw + "\"\n"))
		if err != nil {
			t.Fatalf("parse (%s): %v", raw, err)
		}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("validate (%s): %v", raw, err)
		}
		if got := cfg.Artifacts.EffectiveCompressAfter(); got != 0 {
			t.Fatalf("compress_after (%s) = %s, want 0", raw, got)
		}
	}
}

func TestArtifactsConfigValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		yaml string
	}{
		{"invalid_mode", "artifacts:\n  mode: invalid\n"},
		{"negative_compress", "artifacts:\n  compress_after: -1h\n"},
		{"bad_compress", "artifacts:\n  compress_after: nope\n"},
		{"zero_keep_completed", "artifacts:\n  keep_completed: 0s\n"},
		{"negative_keep_completed", "artifacts:\n  keep_completed: -2h\n"},
		{"zero_keep_failed", "artifacts:\n  keep_failed: 0\n"},
		{"negative_keep_failed", "artifacts:\n  keep_failed: -5h\n"},
		{"zero_sweep_interval", "artifacts:\n  sweep_interval: 0s\n"},
		{"negative_sweep_interval", "artifacts:\n  sweep_interval: -1m\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Parse([]byte("instance_id: test-inst\n" + tc.yaml))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if err := cfg.Validate(); err == nil {
				t.Fatalf("expected validation error for %s, got nil", tc.name)
			}
		})
	}
}

func TestEffectiveArtifactStateDir(t *testing.T) {
	cfg := &Config{StateDir: "/var/lib/qf"}
	if got := EffectiveArtifactStateDir(cfg, "/var/lib/qf/fleet.db"); got != "/var/lib/qf" {
		t.Fatalf("normal = %q", got)
	}
	if got := EffectiveArtifactStateDir(cfg, "/tmp/override/custom.db"); got != filepath.Clean("/tmp/override") {
		t.Fatalf("db override = %q", got)
	}
	if got := EffectiveArtifactStateDir(&Config{}, "/tmp/nssd/fleet.db"); got != filepath.Clean("/tmp/nssd") {
		t.Fatalf("empty state_dir with db = %q", got)
	}
	if got := EffectiveArtifactStateDir(&Config{}, ""); got != "" {
		t.Fatalf("empty both = %q, want empty", got)
	}
	if got := EffectiveArtifactStateDir(cfg, ""); got != "/var/lib/qf" {
		t.Fatalf("empty dbPath = %q, want /var/lib/qf", got)
	}
}
