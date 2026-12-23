package api

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestUsageConsumptionEndpoint(t *testing.T) {
	_, _, ts := newTestServer(t, Options{Token: "secret"})
	get := func(path, token string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(body)
	}
	if code, body := get("/usage/consumption", "secret"); code != http.StatusOK ||
		!strings.Contains(body, `"limit":200`) || !strings.Contains(body, `"groups":[]`) {
		t.Fatalf("got %d %s", code, body)
	}
	if code, _ := get("/usage/consumption", ""); code != http.StatusUnauthorized {
		t.Fatalf("without token: %d", code)
	}
	for _, limit := range []string{"0", "1001", "x", ""} {
		if code, _ := get("/usage/consumption?limit="+limit, "secret"); code != http.StatusBadRequest {
			t.Errorf("limit=%q: %d", limit, code)
		}
	}
}
