package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPoolUsagePluginParseAndValidate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "fleet.yaml")
	yamlBody := `
instance_id: test-inst
pools:
  agy-gemini:
    weekly_hours: 168
    usage_plugin: "/opt/quota-fleet/plugins/agy_usage.py"
  plain:
    weekly_hours: 168
`
	if err := os.WriteFile(path, []byte(yamlBody), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.Pools["agy-gemini"].UsagePlugin; got != "/opt/quota-fleet/plugins/agy_usage.py" {
		t.Fatalf("UsagePlugin = %q, want plugin path", got)
	}
	if got := cfg.Pools["plain"].UsagePlugin; got != "" {
		t.Fatalf("plain UsagePlugin = %q, want empty", got)
	}

	for _, bad := range []string{"/opt/plugin\x00.py", "/opt/plugin\n.py", "/opt/plugin\r.py"} {
		cfgBad := &Config{
			InstanceID: "test-inst",
			Pools: map[string]PoolConfig{
				"p": {WeeklyHours: 168, UsagePlugin: bad},
			},
		}
		err := cfgBad.Validate()
		if err == nil || !strings.Contains(err.Error(), "usage_plugin") {
			t.Errorf("Validate(%q) = %v, want usage_plugin error", bad, err)
		}
	}
}
