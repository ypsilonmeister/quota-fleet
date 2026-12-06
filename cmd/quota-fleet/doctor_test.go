package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/doctor"
)

func TestRunDoctorCLIHumanJSONConsistencyAndExitCodes(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "fleet.yaml")
	yamlText := `instance_id: "fleet-docker-example"
state_dir: "` + filepath.Join(dir, "state") + `"
evaluator:
  mode: typed-only
`
	if err := os.WriteFile(cfgPath, []byte(yamlText), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Default JSON output: WARN present (example instance_id + uninitialized state_dir/db), FAIL=0 -> exit 0.
	var jsonOut, jsonErr bytes.Buffer
	codeJSON := run([]string{"doctor", "--config", cfgPath, "--json"}, &jsonOut, &jsonErr)
	if codeJSON != 0 {
		t.Fatalf("expected exit 0, got %d stderr=%s", codeJSON, jsonErr.String())
	}
	var rep doctor.Report
	if err := json.Unmarshal(jsonOut.Bytes(), &rep); err != nil {
		t.Fatalf("invalid JSON output: %v\n%s", err, jsonOut.String())
	}
	if rep.SchemaVersion != 1 || rep.Summary.Fail != 0 || rep.Summary.Warn == 0 {
		t.Fatalf("unexpected report summary: %+v", rep.Summary)
	}

	// 2. Human output contains every check ID and reason_code from JSON report.
	var humanOut, humanErr bytes.Buffer
	codeHuman := run([]string{"doctor", "--config", cfgPath}, &humanOut, &humanErr)
	if codeHuman != codeJSON {
		t.Fatalf("human exit %d != json exit %d", codeHuman, codeJSON)
	}
	for _, c := range rep.Checks {
		if !strings.Contains(humanOut.String(), c.ID) || !strings.Contains(humanOut.String(), c.ReasonCode) {
			t.Fatalf("human output missing check %s (%s):\n%s", c.ID, c.ReasonCode, humanOut.String())
		}
	}

	// 3. --strict with WARN and FAIL=0 -> exit 2.
	var strictOut, strictErr bytes.Buffer
	codeStrict := run([]string{"doctor", "--config", cfgPath, "--strict", "--json"}, &strictOut, &strictErr)
	if codeStrict != 2 {
		t.Fatalf("expected --strict exit 2, got %d", codeStrict)
	}

	// 4. Invalid CLI flag must exit 1 and NEVER echo raw input fragments (§5.1).
	var badOut, badErr bytes.Buffer
	codeBad := run([]string{"doctor", "--bogus-flag=dummy-cli-secret-99999"}, &badOut, &badErr)
	if codeBad != 1 {
		t.Fatalf("expected invalid flag exit 1, got %d", codeBad)
	}
	if strings.Contains(badOut.String()+badErr.String(), "dummy-cli-secret-99999") || strings.Contains(badOut.String()+badErr.String(), "bogus-flag") {
		t.Fatalf("invalid CLI argument leaked into output: stdout=%q stderr=%q", badOut.String(), badErr.String())
	}
}

func TestRunDoctorCLIUnvalidatedEvaluatorModeAndTZNoLeakInJSONAndHuman(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "fleet.yaml")
	const (
		synthEvalMode = "dummy-cli-invalid-eval-mode-99999"
		synthTZ       = "Invalid/Synthetic-CLI-TZ-99999"
	)
	yamlText := `instance_id: "cli-test-1"
state_dir: "` + filepath.Join(dir, "state") + `"
evaluator:
  mode: "` + synthEvalMode + `"
`
	if err := os.WriteFile(cfgPath, []byte(yamlText), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TZ", synthTZ)

	var jsonOut, jsonErr bytes.Buffer
	codeJSON := run([]string{"doctor", "--config", cfgPath, "--json"}, &jsonOut, &jsonErr)
	if codeJSON != 1 {
		t.Fatalf("expected JSON exit 1, got %d stderr=%s", codeJSON, jsonErr.String())
	}
	var rep doctor.Report
	if err := json.Unmarshal(jsonOut.Bytes(), &rep); err != nil {
		t.Fatalf("invalid JSON output: %v\n%s", err, jsonOut.String())
	}
	var evalCheck, tzCheck *doctor.Check
	for i := range rep.Checks {
		switch rep.Checks[i].ID {
		case "optional.evaluator":
			evalCheck = &rep.Checks[i]
		case "clock.timezone":
			tzCheck = &rep.Checks[i]
		}
	}
	if evalCheck == nil || evalCheck.Status != doctor.StatusFail || evalCheck.ReasonCode != doctor.ReasonConfigValidationError {
		t.Fatalf("expected optional.evaluator FAIL config_validation_error, got %+v", evalCheck)
	}
	if tzCheck == nil || tzCheck.Status != doctor.StatusWarn || tzCheck.ReasonCode != doctor.ReasonTimezoneInvalidOrMissingTZData {
		t.Fatalf("expected clock.timezone WARN timezone_invalid_or_missing_tzdata, got %+v", tzCheck)
	}

	var humanOut, humanErr bytes.Buffer
	codeHuman := run([]string{"doctor", "--config", cfgPath}, &humanOut, &humanErr)
	if codeHuman != 1 {
		t.Fatalf("expected human exit 1, got %d stderr=%s", codeHuman, humanErr.String())
	}

	combined := jsonOut.String() + jsonErr.String() + humanOut.String() + humanErr.String()
	for _, needle := range []string{synthEvalMode, synthTZ} {
		if strings.Contains(combined, needle) {
			t.Fatalf("unvalidated value %q leaked into CLI output:\nJSON=%s\nHUMAN=%s", needle, jsonOut.String(), humanOut.String())
		}
	}
}
