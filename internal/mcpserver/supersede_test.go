package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCreateJobSendsSupersedeKey(t *testing.T) {
	var got map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"job":{"id":1},"created":true}`)
	}))
	defer ts.Close()
	client, err := NewClient(ts.URL, "", ts.Client())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.CreateJob(context.Background(), CreateJobInput{Title: "t", SupersedeKey: "o/r#1/publish"}); err != nil {
		t.Fatal(err)
	}
	if got["supersede_key"] != "o/r#1/publish" {
		t.Fatalf("sent %v", got)
	}
}
