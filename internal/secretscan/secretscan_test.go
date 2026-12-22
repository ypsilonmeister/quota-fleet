package secretscan

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// Key-shaped values are assembled at run time so that this repository stays publishable.
func dummy(prefix string, n int) string {
	const alphabet = "a1B2c3D4e5F6g7H8i9J0kLmNoPqRsTuVwXyZ"
	return prefix + strings.Repeat(alphabet, n/len(alphabet)+1)[:n]
}

func pemKey(body string) string {
	dash := strings.Repeat("-", 5)
	return dash + "BEGIN RSA PRIVATE " + "KEY" + dash + "\n" + body + "\n" + dash + "END RSA PRIVATE " + "KEY" + dash
}

func newScanner(t testing.TB, o Options) *Scanner {
	t.Helper()
	o.Key = []byte("test-key")
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func rulesOf(t *testing.T, s *Scanner, p Phase, in ...Input) []string {
	t.Helper()
	var out []string
	if err := s.Walk(context.Background(), p, func(f Finding) error {
		out = append(out, f.Rule)
		return nil
	}, in...); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRules(t *testing.T) {
	s := newScanner(t, Options{})
	for _, tc := range []struct {
		name, text string
		want       []string
	}{
		{"github classic", "use " + dummy("ghp_", 36), []string{"github-token"}},
		{"github fine grained", dummy("github_pat_", 40), []string{"github-token"}},
		{"github short", dummy("ghp_", 10), nil},
		{"anthropic", dummy("sk-ant-", 40), []string{"anthropic-key"}},
		{"openai", dummy("sk-", 48), []string{"openai-key"}},
		{"openai project", dummy("sk-proj-", 48), []string{"openai-key"}},
		{"slug", "task-" + dummy("", 40), nil},
		{"google", dummy("AIza", 35), []string{"google-api-key"}},
		{"aws", "AKIA" + "ABCDEFGHIJKLMNOP", []string{"aws-access-key"}},
		{"slack", dummy("xoxb-", 20), []string{"slack-token"}},
		{"webhook", "https://hooks.slack.com/services/" + dummy("T", 30), []string{"slack-webhook"}},
		{"two on a line", dummy("ghp_", 36) + " " + dummy("ghp_", 36), []string{"github-token", "github-token"}},
		{"format key with an excluded word", dummy("ghp_", 30) + "example000", []string{"github-token"}},
		{"url", "postgres://app:s3cr3tpass@db/x", []string{"url-credentials"}},
		{"url placeholder", "postgres://app:${PASSWORD}@db/x", nil},
		{"url without password", "https://github.com/o/r", nil},
		{"assignment", "DB_PASSWORD=" + dummy("", 20), []string{"secret-assignment"}},
		{"quoted assignment", `"api_key": "` + dummy("", 20) + `"`, []string{"secret-assignment"}},
		{"same value both rules", "GITHUB_TOKEN=" + dummy("ghp_", 36), []string{"github-token", "secret-assignment"}},
		{"short assignment", "TOKEN=abc123", nil},
		{"env reference", "API_TOKEN=$SOME_LONG_VARIABLE_NAME", nil},
		{"braced reference", "API_TOKEN=${SOME_LONG_VARIABLE_NAME}", nil},
		{"template", "token: {{verdict.nonce}}", nil},
		{"angle", "API_KEY=<your-api-key-goes-here>", nil},
		{"repeated", "SECRET=xxxxxxxxxxxxxxxxxxxxxxxx", nil},
		{"placeholder word", "SECRET=changeme-changeme-1", nil},
		{"code call", "token := client.installationToken(ctx, repo)", nil},
		{"code selector", "Token: response.AccessTokenValue", nil},
		{"prose", `password: "please ask the operator"`, nil},
		{"public key", "-----BEGIN PUBLIC KEY-----\nMFkw\n-----END PUBLIC KEY-----", nil},
		{"private key", pemKey("MIIEowIBAAKCAQEA"), []string{"private-key"}},
		{"unterminated key", strings.SplitN(pemKey("MIIE"), "\n-----END", 2)[0], []string{"private-key"}},
		{"embedded key", `"key": "` + strings.ReplaceAll(pemKey("MIIE"), "\n", `\n`) + `"`, []string{"private-key"}},
	} {
		if got := rulesOf(t, s, PhaseRegister, TextInput(SourceField, "f", tc.text)); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestConfiguredRules(t *testing.T) {
	known := dummy("zz", 20)
	s := newScanner(t, Options{KnownValues: []string{known, "short"}, InternalHosts: []string{"db01.corp.example"},
		Rules: []Rule{{ID: "corp", Pattern: `corp_[a-z0-9]{8}`, Phases: []string{"publish"}}}})
	in := TextInput(SourceField, "f", "x "+known+" short DB01.corp.example. corp_abcdefgh xdb01.corp.example db01.corp.example.org")
	if got := rulesOf(t, s, PhaseRegister, in); !slices.Equal(got, []string{"known-value"}) {
		t.Fatalf("register: %v", got)
	}
	if got := rulesOf(t, s, PhasePublish, in); !slices.Equal(got, []string{"known-value", "internal-host", "corp"}) {
		t.Fatalf("publish: %v", got)
	}
	for _, r := range []Rule{{ID: "a", Pattern: "a\\nb"}, {ID: "a", Pattern: "a\\s+b"}, {ID: "a", Pattern: "(?s)a.b"}, {ID: "a", Pattern: "("}, {ID: "github-token", Pattern: "a"}, {ID: "a", Pattern: "a", Phases: []string{"x"}}} {
		if ValidateRules([]Rule{r}) == nil {
			t.Errorf("accepted %+v", r)
		}
	}
	if ValidateRules([]Rule{{ID: "a", Pattern: "x"}, {ID: "a", Pattern: "y"}}) == nil {
		t.Error("accepted a duplicate id")
	}
}

func TestAllowancesDoNotHideLaterFindings(t *testing.T) {
	s := newScanner(t, Options{})
	allowedValue, other := dummy("ghp_", 36), dummy("ghp_", 40)
	fp := s.Fingerprint("github-token", allowedValue)
	in := TextInput(SourceField, "f", strings.Repeat(allowedValue+"\n", 100)+other)
	res, err := s.Scan(context.Background(), PhaseRegister, func(_, f string) bool { return f == fp }, in)
	if err != nil || res.BlockedTotal != 1 || res.AllowedTotal != 100 || len(res.Blocked) != 1 || res.Blocked[0].Line != 101 {
		t.Fatalf("%+v %v", res, err)
	}
	res, err = s.Scan(context.Background(), PhaseRegister, nil, TextInput(SourceField, "f", strings.Repeat(other+"\n", 150)))
	if err != nil || res.BlockedTotal != 150 || len(res.Blocked) != MaxBlocked {
		t.Fatalf("%d %d %v", res.BlockedTotal, len(res.Blocked), err)
	}
	walked := 0
	stop := errors.New("stop")
	err = s.Walk(context.Background(), PhaseRegister, func(Finding) error {
		if walked++; walked == 120 {
			return stop
		}
		return nil
	}, TextInput(SourceField, "f", strings.Repeat(other+"\n", 150)))
	if !errors.Is(err, stop) || walked != 120 {
		t.Fatalf("walked %d, %v", walked, err)
	}
}

func TestOverlappingRulesAreJudgedSeparately(t *testing.T) {
	key := pemKey("MIIEowIBAAKCAQEA")
	s := newScanner(t, Options{Rules: []Rule{{ID: "header", Pattern: "BEGIN RSA"}}})
	res, err := s.Scan(context.Background(), PhaseRegister, func(rule, _ string) bool { return rule == "private-key" }, TextInput(SourceField, "f", key))
	if err != nil || res.BlockedTotal != 1 || res.Blocked[0].Rule != "header" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestPrivateKeyRangeAndDiff(t *testing.T) {
	s := newScanner(t, Options{})
	fingerprint := func(in Input) []string {
		var out []string
		_ = s.Walk(context.Background(), PhasePublish, func(f Finding) error {
			out = append(out, f.Fingerprint)
			return nil
		}, in)
		return out
	}
	a := fingerprint(TextInput(SourceField, "f", pemKey("AAAA")))
	b := fingerprint(TextInput(SourceField, "f", pemKey("BBBB")))
	if len(a) != 1 || len(b) != 1 || a[0] == b[0] || !reflect.DeepEqual(a, fingerprint(TextInput(SourceField, "f", "  "+strings.ReplaceAll(pemKey("AAAA"), "\n", "\r\n  ")))) {
		t.Fatalf("fingerprints: %v %v", a, b)
	}
	pem := strings.Split(pemKey("NEWBODY"), "\n")
	lines, err := ParsePatch("@@ -1,3 +1,3 @@\n " + pem[0] + "\n-OLD\n+" + pem[1] + "\n " + pem[2])
	if err != nil {
		t.Fatal(err)
	}
	if got := fingerprint(Input{Source: SourceDiff, Name: "k.pem", Lines: lines}); len(got) != 1 {
		t.Fatalf("replaced body: %v", got)
	}
	for i := range lines {
		lines[i].Context = true
	}
	if got := fingerprint(Input{Source: SourceDiff, Name: "k.pem", Lines: lines}); len(got) != 0 {
		t.Fatalf("context only: %v", got)
	}
}

func TestParsePatch(t *testing.T) {
	got, err := ParsePatch("@@ -1,2 +1,2 @@ func x\n a\r\n-b\n+c\r\n\\ No newline at end of file\n@@ -10 +20 @@\n-x\n+y")
	want := []Line{{No: 1, Text: "a", Context: true}, {No: 2, Text: "c"}, {No: 20, Text: "y"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v %v", got, err)
	}
	for _, bad := range []string{"+a", "@@ -1 +1,2 @@\n+a", "@@ -1 +1 @@\n+a\n+b", "@@ -1 +1 @@\n?"} {
		if _, err := ParsePatch(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestEnvFileAndWithheldName(t *testing.T) {
	s := newScanner(t, Options{})
	change := func(repo, name string) Input { return Input{Source: SourceDiff, Repo: repo, Name: name} }
	for name, want := range map[string]int{".env": 1, "a/.env.local": 1, ".env.example": 0, "a/.env.sample": 0, ".env.template": 0, "env.go": 0} {
		if got := rulesOf(t, s, PhasePublish, change("o/r", name)); len(got) != want {
			t.Errorf("%s: %v", name, got)
		}
	}
	if s.Fingerprint(RuleEnvFile, "o/r\x00.env") == s.Fingerprint(RuleEnvFile, "o/s\x00.env") {
		t.Error("env-file allowance crosses repositories")
	}
	token := dummy("ghp_", 36)
	var found Finding
	_ = s.Walk(context.Background(), PhasePublish, func(f Finding) error { found = f; return nil },
		Input{Source: SourceDiff, Name: "dir/" + token, Lines: []Line{{No: 1, Text: token}}})
	if found.Name != Withheld || found.Path() != "dir/"+token {
		t.Fatalf("name %q", found.Name)
	}
}

func TestLargeInputAndCancel(t *testing.T) {
	s := newScanner(t, Options{})
	in := TextInput(SourceField, "f", strings.Repeat("token=a.b ", 100_000))
	if _, err := s.Scan(context.Background(), PhaseRegister, nil, in); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Scan(ctx, PhaseRegister, nil, in); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

func FuzzScan(f *testing.F) {
	s := newScanner(f, Options{InternalHosts: []string{"h.example"}})
	f.Add("-----BEGIN PRIVATE KEY----- token: \"x\" h.example ://a:b@c")
	f.Fuzz(func(t *testing.T, text string) {
		if _, err := s.Scan(context.Background(), PhasePublish, nil, TextInput(SourceField, text, text)); err != nil {
			t.Fatal(err)
		}
		_, _ = ParsePatch(text)
	})
}

func TestJSONInputsReadsPastTheDepthLimit(t *testing.T) {
	deep := strings.Repeat(`{"a":[`, 3000) + `"bottom"` + strings.Repeat(`]}`, 3000)
	var dst struct {
		Instructions string `json:"instructions"`
	}
	in := JSONInputs([]byte(`{"x":`+deep+`,"instructions":"later"}`), &dst)
	found := map[string]string{}
	for _, i := range in {
		found[i.Lines[0].Text] = i.Name
		if strings.Count(i.Name, ".") > maxJSONDepth {
			t.Fatalf("path is not bounded: %d bytes", len(i.Name))
		}
	}
	if found["later"] != "instructions" || found["bottom"] == "" {
		t.Fatalf("strings were skipped: %d inputs", len(in))
	}
}

func TestAssignmentNeedsADotToBeCode(t *testing.T) {
	sc, err := New(Options{Key: []byte(strings.Repeat("k", 32))})
	if err != nil {
		t.Fatal(err)
	}
	literal := strings.Repeat("Qwer", 5) + "Z"
	for _, phase := range []Phase{PhaseRegister, PhasePublish} {
		for text, want := range map[string]int{
			"PASSWORD=" + literal:                  1,
			`PASSWORD="` + literal + `"`:           1,
			"password = settings.DatabasePassword": 0,
			"Token: &options.RegistrationToken,":   0,
		} {
			res, err := sc.Scan(context.Background(), phase, nil, TextInput(SourceField, "instructions", text))
			if err != nil || res.BlockedTotal != want {
				t.Errorf("%v %q: %d %v", phase, text, res.BlockedTotal, err)
			}
		}
	}
}
