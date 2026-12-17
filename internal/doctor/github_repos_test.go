package doctor

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

func TestPublishRepoMembership(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(t.TempDir(), "app.pem")
	writeFileMode(t, keyPath, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600)

	for _, tc := range []struct {
		name       string
		legacy     map[string]config.ChainPublishRepository
		listStatus int
		status     Status
		reason     string
	}{
		{"no legacy list", nil, 200, StatusPass, ReasonOK},
		{"matching", map[string]config.ChainPublishRepository{"owner/repo": {NodeID: "R_1"}}, 200, StatusWarn, ReasonGitHubLegacyRepositoriesIgnored},
		{"missing", map[string]config.ChainPublishRepository{"owner/gone": {NodeID: "R_1"}}, 200, StatusFail, ReasonGitHubRepoMembershipMismatch},
		{"node changed", map[string]config.ChainPublishRepository{"owner/repo": {NodeID: "old"}}, 200, StatusFail, ReasonGitHubRepoMembershipMismatch},
		{"list fails", nil, 500, StatusFail, ReasonGitHubProbeFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			revoked := false
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "POST /app/installations/7/access_tokens":
					w.WriteHeader(http.StatusCreated)
					_, _ = io.WriteString(w, `{"token":"list-token"}`)
				case "GET /installation/repositories":
					w.WriteHeader(tc.listStatus)
					_, _ = io.WriteString(w, `{"total_count":1,"repositories":[{"full_name":"Owner/Repo","node_id":"R_1"}]}`)
				case "DELETE /installation/token":
					revoked = r.Header.Get("Authorization") == "Bearer list-token"
					w.WriteHeader(http.StatusNoContent)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			cfg := &config.Config{Chains: config.ChainsConfig{Publish: config.ChainPublishConfig{Enabled: true, LegacyRepositories: tc.legacy}}}
			got := checkPublishRepoMembership(context.Background(), srv.Client(), srv.URL, "jwt",
				githubAppSpec{idPrefix: "github.chains_publish", installationID: 7, keyFile: keyPath}, cfg)
			if got.Status != tc.status || got.ReasonCode != tc.reason || !revoked {
				t.Fatalf("revoked=%v check=%+v", revoked, got)
			}
		})
	}
}
