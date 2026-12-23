package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestProjectsCommand(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"mode":"shadow","projects":[{"project":"","pool":"codex","used":3,"status":"ok"},
			{"project":"fleet","pool":"codex","weekly_percent":30,"used":31,"reached":true,"status":"ok"}],"pools":[]}`))
	}))
	defer ts.Close()
	var out, errOut bytes.Buffer
	if code := run([]string{"projects", "--url", ts.URL}, &out, &errOut); code != 0 {
		t.Fatalf("code %d: %s", code, errOut.String())
	}
	for _, want := range []string{"mode: shadow", "(unspecified)", "fleet", "true"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in:\n%s", want, out.String())
		}
	}
}
