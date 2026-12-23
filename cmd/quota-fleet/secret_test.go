package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDirectJobCreateScansSecrets(t *testing.T) {
	// Assembled at run time so that this repository stays publishable.
	value := "gh" + "p_" + strings.Repeat("Ab3", 13)
	db := filepath.Join(t.TempDir(), "fleet.db")
	for name, args := range map[string][]string{
		"instructions": {"--title", "t", "--instructions", value},
		"bad workdir":  {"--title", "t", "--workdir", value},
	} {
		var out, errOut bytes.Buffer
		code := run(append([]string{"job", "create", "--direct", "--db", db, "--config", filepath.Join(t.TempDir(), "none.yaml")}, args...), &out, &errOut)
		if code == 0 || !strings.Contains(errOut.String(), "github-token") || strings.Contains(out.String()+errOut.String(), value) {
			t.Errorf("%s: code=%d %s%s", name, code, out.String(), errOut.String())
		}
	}
	var out, errOut bytes.Buffer
	if code := run([]string{"job", "list", "--status", "queued", "--db", db}, &out, &errOut); code != 0 || strings.Contains(out.String(), value) {
		t.Fatalf("list: %d %s %s", code, out.String(), errOut.String())
	}
}

func TestChainDefinitionYAMLErrorDoesNotQuoteContent(t *testing.T) {
	value := "zzUnknownSecretValue0123"
	path := filepath.Join(t.TempDir(), "def.yaml")
	if err := os.WriteFile(path, []byte("title: ok\nrequest_id: [\n  *"+value+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := run([]string{"chain", "create", "-f", path}, &out, &errOut); code == 0 || strings.Contains(out.String()+errOut.String(), value) {
		t.Fatalf("%d %s%s", code, out.String(), errOut.String())
	}
}
