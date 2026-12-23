package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func TestJobCreateSupersedeKey(t *testing.T) {
	var got map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"job":{"id":1,"status":"queued"},"created":true}`)
	}))
	defer ts.Close()
	t.Setenv("QUOTA_FLEET_TOKEN", "")
	cfg := filepath.Join(t.TempDir(), "absent.yaml")
	var stdout, stderr bytes.Buffer
	if code := runJob([]string{"create", "--url", ts.URL, "--title", "t", "--supersede-key", "k"}, &stdout, &stderr); code != 0 {
		t.Fatalf("api: %d %s", code, stderr.String())
	}
	if got["supersede_key"] != "k" {
		t.Fatalf("sent %v", got)
	}

	db := filepath.Join(t.TempDir(), "fleet.db")
	direct := []string{"create", "--direct", "--db", db, "--config", cfg, "--title", "t", "--request-id", "r"}
	for _, c := range []struct {
		key  string
		code int
	}{{"k", 0}, {"k", 0}, {"other", 1}, {"", 1}} {
		stderr.Reset()
		if code := runJob(append(direct, "--supersede-key", c.key), &stdout, &stderr); code != c.code {
			t.Fatalf("direct key %q: %d %s", c.key, code, stderr.String())
		}
	}
}
