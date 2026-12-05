package runtime

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"
)

// GitHubAPIBaseURL is the fixed GitHub REST/GraphQL API origin.
const GitHubAPIBaseURL = githubAPI

// MaxGitHubResponseBytes bounds one GitHub API response read by read-only helpers.
const MaxGitHubResponseBytes = maxStateResponseBytes

// NewGitHubHTTPClient constructs an HTTP client that bypasses environment proxies
// and rejects all HTTP redirects.
func NewGitHubHTTPClient(timeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &http.Client{
		Transport:     transport,
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// ParseGitHubAppPrivateKey parses a PKCS1 or PKCS8 PEM-encoded RSA private key.
func ParseGitHubAppPrivateKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("invalid PEM block")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("invalid RSA private key")
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("private key is not RSA")
	}
	return key, nil
}

// SignGitHubAppJWT signs a short-lived RS256 GitHub App JWT using keyFile.
func SignGitHubAppJWT(appID int64, keyFile string, now time.Time) (string, error) {
	if appID <= 0 {
		return "", errors.New("invalid app_id")
	}
	raw, err := os.ReadFile(keyFile)
	if err != nil {
		return "", errors.New("failed to read private key file")
	}
	key, err := ParseGitHubAppPrivateKey(raw)
	if err != nil {
		return "", err
	}
	if now.IsZero() {
		now = time.Now()
	}
	encode := base64.RawURLEncoding.EncodeToString
	payload := fmt.Sprintf(`{"iss":"%d","iat":%d,"exp":%d}`, appID, now.Add(-time.Minute).Unix(), now.Add(8*time.Minute).Unix())
	jwt := encode([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + encode([]byte(payload))
	hash := sha256.Sum256([]byte(jwt))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, hash[:])
	if err != nil {
		return "", errors.New("failed to sign JWT")
	}
	return jwt + "." + encode(sig), nil
}
