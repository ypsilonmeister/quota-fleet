package config

import "testing"

func TestResumeRejectScanLinesValidation(t *testing.T) {
	base := func(v string) []byte {
		return []byte("instance_id: t\nhosts:\n  h:\n    transport: local\n    os: linux\nagents:\n  agy:\n    resume_reject_scan_lines: " + v + "\n")
	}
	for _, tc := range []struct {
		v  string
		ok bool
	}{{"1", true}, {"5", true}, {"0", true}, {"6", false}, {"-1", false}} {
		cfg, err := Parse(base(tc.v))
		if err != nil {
			t.Fatal(err)
		}
		err = cfg.Validate()
		if (err == nil) != tc.ok {
			t.Errorf("scan lines %s: err=%v, want ok=%v", tc.v, err, tc.ok)
		}
	}
}
