//go:build unix

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/doctor"
)

func TestDoctorTZSubprocessHelper(t *testing.T) {
	if os.Getenv("QF_DOCTOR_TZ_HELPER") != "1" {
		return
	}
	if expectLoc := os.Getenv("QF_EXPECT_LOCAL_LOC"); expectLoc != "" {
		if got := time.Now().Location().String(); got != expectLoc {
			fmt.Fprintf(os.Stderr, "unexpected time.Local location: got=%q want=%q\n", got, expectLoc)
			os.Exit(99)
		}
	}
	if expectLoad := os.Getenv("QF_EXPECT_LOAD_OK"); expectLoad != "" {
		if _, err := time.LoadLocation(expectLoad); err != nil {
			fmt.Fprintf(os.Stderr, "expected time.LoadLocation(%q) to succeed: %v\n", expectLoad, err)
			os.Exit(98)
		}
	}
	var args []string
	for i, a := range os.Args {
		if a == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	os.Exit(run(args, os.Stdout, os.Stderr))
}

func runDoctorInSubprocess(t *testing.T, extraEnv []string, cliArgs ...string) (int, string, string) {
	t.Helper()
	cmdArgs := append([]string{"-test.run=^TestDoctorTZSubprocessHelper$", "--"}, cliArgs...)
	cmd := exec.Command(os.Args[0], cmdArgs...)
	env := make([]string, 0, len(os.Environ())+len(extraEnv)+1)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "TZ=") || strings.HasPrefix(kv, "ZONEINFO=") ||
			strings.HasPrefix(kv, "QF_DOCTOR_TZ_HELPER=") ||
			strings.HasPrefix(kv, "QF_EXPECT_LOCAL_LOC=") ||
			strings.HasPrefix(kv, "QF_EXPECT_LOAD_OK=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "QF_DOCTOR_TZ_HELPER=1")
	env = append(env, extraEnv...)
	cmd.Env = env

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			exitCode = ee.ExitCode()
		} else {
			t.Fatalf("subprocess failed to start: %v", err)
		}
	}
	return exitCode, stdout.String(), stderr.String()
}

func TestRunDoctorCLISubprocessTZNonDisclosureAndValidIANA(t *testing.T) {
	utcBytes, err := os.ReadFile("/usr/share/zoneinfo/UTC")
	if err != nil {
		utcBytes, err = os.ReadFile("/usr/share/zoneinfo/Etc/UTC")
	}
	if err != nil {
		t.Skipf("system UTC tzdata not found: %v", err)
	}

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "fleet.yaml")
	yamlText := fmt.Sprintf(`instance_id: "cli-tz-subproc-1"
state_dir: %q
evaluator:
  mode: typed-only
`, filepath.Join(dir, "state"))
	if err := os.WriteFile(cfgPath, []byte(yamlText), 0o600); err != nil {
		t.Fatal(err)
	}

	const synthName = "SyntheticTZSubproc99999"
	zoneDir := filepath.Join(dir, "synth-zoneinfo-99999")
	if err := os.MkdirAll(zoneDir, 0o700); err != nil {
		t.Fatal(err)
	}
	synthFile := filepath.Join(zoneDir, synthName)
	if err := os.WriteFile(synthFile, utcBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	findTZCheck := func(t *testing.T, jsonOut string) doctor.Check {
		t.Helper()
		var rep doctor.Report
		if err := json.Unmarshal([]byte(jsonOut), &rep); err != nil {
			t.Fatalf("invalid JSON output: %v\n%s", err, jsonOut)
		}
		for _, c := range rep.Checks {
			if c.ID == "clock.timezone" {
				return c
			}
		}
		t.Fatalf("clock.timezone check missing from report: %s", jsonOut)
		return doctor.Check{}
	}

	t.Run("absolute_path_TZ_hides_location_and_warns", func(t *testing.T) {
		env := []string{
			"TZ=" + synthFile,
			"QF_EXPECT_LOCAL_LOC=" + synthFile,
		}
		codeJSON, jsonOut, jsonErr := runDoctorInSubprocess(t, env, "doctor", "--config", cfgPath, "--json")
		if codeJSON != 0 {
			t.Fatalf("expected exit 0 (WARN only), got %d stderr=%s", codeJSON, jsonErr)
		}
		c := findTZCheck(t, jsonOut)
		if c.Status != doctor.StatusWarn || c.ReasonCode != doctor.ReasonTimezoneInvalidOrMissingTZData {
			t.Fatalf("expected clock.timezone WARN %s, got %+v", doctor.ReasonTimezoneInvalidOrMissingTZData, c)
		}
		if _, hasLoc := c.Detail["location"]; hasLoc {
			t.Fatalf("expected detail.location omitted for absolute-path TZ, got %+v", c.Detail)
		}
		if _, hasTZEnv := c.Detail["tz_env"]; hasTZEnv {
			t.Fatalf("expected detail.tz_env omitted for absolute-path TZ, got %+v", c.Detail)
		}

		codeHuman, humanOut, humanErr := runDoctorInSubprocess(t, env, "doctor", "--config", cfgPath)
		if codeHuman != 0 {
			t.Fatalf("expected human exit 0, got %d stderr=%s", codeHuman, humanErr)
		}
		combined := jsonOut + jsonErr + humanOut + humanErr
		for _, needle := range []string{synthFile, synthName, "synth-zoneinfo-99999"} {
			if strings.Contains(combined, needle) {
				t.Fatalf("unvalidated TZ path %q leaked into subprocess output:\nJSON=%s\nHUMAN=%s", needle, jsonOut, humanOut)
			}
		}
	})

	t.Run("zoneinfo_synthetic_TZ_hides_both_fields_and_warns", func(t *testing.T) {
		env := []string{
			"ZONEINFO=" + zoneDir,
			"TZ=" + synthName,
			"QF_EXPECT_LOAD_OK=" + synthName,
		}
		codeJSON, jsonOut, jsonErr := runDoctorInSubprocess(t, env, "doctor", "--config", cfgPath, "--json")
		if codeJSON != 0 {
			t.Fatalf("expected exit 0 (WARN only), got %d stderr=%s", codeJSON, jsonErr)
		}
		c := findTZCheck(t, jsonOut)
		if c.Status != doctor.StatusWarn || c.ReasonCode != doctor.ReasonTimezoneInvalidOrMissingTZData {
			t.Fatalf("expected clock.timezone WARN %s, got %+v", doctor.ReasonTimezoneInvalidOrMissingTZData, c)
		}
		if loc, hasLoc := c.Detail["location"]; hasLoc && loc == synthName {
			t.Fatalf("expected synthetic ZONEINFO name excluded from detail.location, got %+v", c.Detail)
		}
		if _, hasTZEnv := c.Detail["tz_env"]; hasTZEnv {
			t.Fatalf("expected detail.tz_env omitted for ZONEINFO synthetic TZ, got %+v", c.Detail)
		}

		codeHuman, humanOut, humanErr := runDoctorInSubprocess(t, env, "doctor", "--config", cfgPath)
		if codeHuman != 0 {
			t.Fatalf("expected human exit 0, got %d stderr=%s", codeHuman, humanErr)
		}
		combined := jsonOut + jsonErr + humanOut + humanErr
		for _, needle := range []string{synthName, zoneDir, "synth-zoneinfo-99999"} {
			if strings.Contains(combined, needle) {
				t.Fatalf("synthetic ZONEINFO TZ %q leaked into subprocess output:\nJSON=%s\nHUMAN=%s", needle, jsonOut, humanOut)
			}
		}
	})

	t.Run("whitespace_padded_TZ_warns_without_leaking_raw_value", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			tz         string
			forbidList []string
		}{
			{
				name:       "leading_trailing_spaces",
				tz:         " Asia/Tokyo ",
				forbidList: []string{" Asia/Tokyo ", "Asia/Tokyo"},
			},
			{
				name:       "whitespace_only",
				tz:         "   ",
				forbidList: []string{`"tz_env"`},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				env := []string{
					"TZ=" + tc.tz,
					"QF_EXPECT_LOCAL_LOC=UTC",
				}
				codeJSON, jsonOut, jsonErr := runDoctorInSubprocess(t, env, "doctor", "--config", cfgPath, "--json")
				if codeJSON != 0 {
					t.Fatalf("TZ=%q: expected exit 0 (WARN only), got %d stderr=%s", tc.tz, codeJSON, jsonErr)
				}
				c := findTZCheck(t, jsonOut)
				if c.Status != doctor.StatusWarn || c.ReasonCode != doctor.ReasonTimezoneInvalidOrMissingTZData {
					t.Fatalf("TZ=%q: expected clock.timezone WARN %s, got %+v", tc.tz, doctor.ReasonTimezoneInvalidOrMissingTZData, c)
				}
				if c.Detail["location"] != "UTC" {
					t.Fatalf("TZ=%q: expected detail.location=UTC, got %+v", tc.tz, c.Detail)
				}
				if gotOff, ok := c.Detail["offset_seconds"].(float64); !ok || gotOff != 0 {
					t.Fatalf("TZ=%q: expected detail.offset_seconds=0, got %+v", tc.tz, c.Detail)
				}
				if _, hasTZEnv := c.Detail["tz_env"]; hasTZEnv {
					t.Fatalf("TZ=%q: expected detail.tz_env omitted, got %+v", tc.tz, c.Detail)
				}

				codeStrict, _, strictErr := runDoctorInSubprocess(t, env, "doctor", "--config", cfgPath, "--json", "--strict")
				if codeStrict != 2 {
					t.Fatalf("TZ=%q: expected --strict exit 2 for WARN, got %d stderr=%s", tc.tz, codeStrict, strictErr)
				}

				codeHuman, humanOut, humanErr := runDoctorInSubprocess(t, env, "doctor", "--config", cfgPath)
				if codeHuman != 0 {
					t.Fatalf("TZ=%q: expected human exit 0, got %d stderr=%s", tc.tz, codeHuman, humanErr)
				}
				combined := jsonOut + jsonErr + humanOut + humanErr
				for _, needle := range tc.forbidList {
					if strings.Contains(combined, needle) {
						t.Fatalf("TZ=%q: forbidden string %q leaked into subprocess output:\nJSON=%s\nHUMAN=%s", tc.tz, needle, jsonOut, humanOut)
					}
				}
			})
		}
	})

	t.Run("valid_IANA_TZ_passes_with_location_and_tz_env", func(t *testing.T) {
		for _, tz := range []string{"UTC", "Asia/Tokyo"} {
			env := []string{
				"TZ=" + tz,
				"QF_EXPECT_LOCAL_LOC=" + tz,
				"QF_EXPECT_LOAD_OK=" + tz,
			}
			codeJSON, jsonOut, jsonErr := runDoctorInSubprocess(t, env, "doctor", "--config", cfgPath, "--json")
			if codeJSON != 0 {
				t.Fatalf("TZ=%s: expected exit 0, got %d stderr=%s", tz, codeJSON, jsonErr)
			}
			c := findTZCheck(t, jsonOut)
			if c.Status != doctor.StatusPass || c.ReasonCode != doctor.ReasonOK {
				t.Fatalf("TZ=%s: expected clock.timezone PASS ok, got %+v", tz, c)
			}
			if c.Detail["location"] != tz || c.Detail["tz_env"] != tz {
				t.Fatalf("TZ=%s: expected detail.location and detail.tz_env=%q, got %+v", tz, tz, c.Detail)
			}

			codeHuman, humanOut, humanErr := runDoctorInSubprocess(t, env, "doctor", "--config", cfgPath)
			if codeHuman != 0 || !strings.Contains(humanOut, "clock.timezone") {
				t.Fatalf("TZ=%s: unexpected human output exit=%d err=%s out=%s", tz, codeHuman, humanErr, humanOut)
			}
		}
	})
}
