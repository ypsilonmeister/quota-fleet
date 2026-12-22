package redact

import (
	"encoding/base64"
	"net/url"
	"strings"
	"testing"
)

func TestPatternsAndCounts(t *testing.T) {
	r := New()
	r.Internal = true
	for _, tc := range []struct{ in, secret string }{
		{"ghp_abcdefghij", "ghp_abcdefghij"},
		{"日本語sk-abcdefgh日本語", "sk-abcdefgh"},
		{"AKIAABCDEFGHIJKLMNOP", "AKIAABCDEFGHIJKLMNOP"},
		{"AIza" + strings.Repeat("a", 35), "AIza"},
		{"xoxb-1234567890", "1234567890"},
		{"eyJhbGci.eyJzdWIi.c2lnbmF0", "c2lnbmF0"},
		{"Authorization: Basic dXNlcjpwYXNz", "dXNlcjpwYXNz"},
		{"https://user:hunter2@example.test/x", "hunter2"},
		{`{"token": "abc123def"}`, "abc123def"},
		{`api_key: 'zzz999'`, "zzz999"},
		{"password=topsecret", "topsecret"},
		{"-----BEGIN PRIVATE KEY-----\nMIIEvQ\n-----END PRIVATE KEY-----", "MIIEvQ"},
		{"MIIEvQ\n-----END PRIVATE KEY-----", "MIIEvQ"},
		{"-----BEGIN PRIVATE KEY-----\nMIIEvQ", "MIIEvQ"},
		{"mail someone@example.test now", "someone@"},
		{"at 192.168.1.20 and", "192.168"},
	} {
		counts := map[string]int{}
		out := r.Mask(tc.in, counts)
		if strings.Contains(out, tc.secret) || len(counts) == 0 {
			t.Errorf("Mask(%q) = %q %v", tc.in, out, counts)
		}
		if again := r.Mask(out, counts); again != out {
			t.Errorf("masking twice changed %q to %q", out, again)
		}
	}
	for _, keep := range []string{"ghp_abcdefghi", "sk-abcdefg", "8.8.8.8", "input_tokens: 5"} {
		if out := r.Mask(keep, nil); out != keep {
			t.Errorf("Mask(%q) = %q", keep, out)
		}
	}
	counts := map[string]int{}
	r.Mask("ghp_abcdefghij ghp_klmnopqrst", counts)
	if counts["github_token"] != 2 {
		t.Errorf("counts = %v", counts)
	}
}

func TestKnownValuesAndFragments(t *testing.T) {
	const secret = "Zq9/kd\"83hf+0aLm"
	r := New()
	r.AddSecret(secret)
	r.AddSecret("abc")
	if r.ShortSkipped() != 1 {
		t.Fatal("short value not counted")
	}
	text := "before " + secret + " after"
	for cut := 0; cut <= len(text); cut++ {
		for _, piece := range []string{text[:cut], text[cut:], text[:cut] + "...", "..." + text[cut:]} {
			out := r.MaskCut(piece, nil)
			for i := 0; i+minFragment <= len(secret); i++ {
				if strings.Contains(out, secret[i:i+minFragment]) {
					t.Fatalf("cut %d: %q keeps a fragment", cut, out)
				}
			}
		}
	}
	for _, form := range []string{secret, jsonEscaped(secret), url.QueryEscape(secret),
		base64.StdEncoding.EncodeToString([]byte(secret)),
		base64.StdEncoding.EncodeToString([]byte("x" + secret + "y")),
		base64.URLEncoding.EncodeToString([]byte("xx" + secret))} {
		if _, found := r.FinalCheck([]byte("a " + form + " b")); !found {
			t.Errorf("FinalCheck misses %q", form)
		}
	}
	r = New()
	r.AddEnvSecret("true")
	if r.Mask("x true", nil) != "x "+Marker {
		t.Error("short env value is not masked")
	}
	if _, found := r.FinalCheck([]byte(`{"a": true}`)); found {
		t.Error("short env value stops the final check")
	}
}
