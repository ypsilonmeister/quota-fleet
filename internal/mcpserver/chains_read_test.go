package mcpserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ypsilonmeister/quota-fleet/internal/api"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func TestChainListBudgetCursorMatchesAPI(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fleet.db")
	st, err := store.Open(ctx, path, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// SQLite compares timestamp strings. An integer second sorts after a fractional
	// second with the same prefix, then IDs break ties within each timestamp.
	ids := []string{"whole-b", "whole-a", "fraction-b", "fraction-a"}
	for i, id := range ids {
		created := "2026-12-04T09:00:00Z"
		if i >= 2 {
			created = "2026-12-04T09:00:00.5Z"
		}
		if _, err := db.Exec(`INSERT INTO chain_runs (id, request_id, owner, title, scope, definition_json, definition_hash,
			definition_version, status, current_seq, revision, round, max_rounds, max_steps, stop_detail, created_at, updated_at)
			VALUES (?, ?, '', 'test', 'owner/repo#4', '{}', 'hash', 2, 'stopped', 1, 1, 0, 3, 7, ?, ?, ?)`,
			id, id, strings.Repeat("あ<&>", 900), created, created); err != nil {
			t.Fatal(err)
		}
	}
	ts := httptest.NewServer(api.NewServer(st, api.Options{}).Handler())
	defer ts.Close()
	client, err := NewClient(ts.URL, "", ts.Client())
	if err != nil {
		t.Fatal(err)
	}
	client.maxMCPFrameBytes = 40000
	query := url.Values{"include_current_step": {"true"}, "status": {"stopped"}, "scope": {"owner/repo#4"}}
	var gotIDs []string
	for range len(ids) {
		out, err := client.doBudgetedList(ctx, "/chains", query, "runs", listCursorChainCreatedID)
		if err != nil {
			t.Fatal(err)
		}
		page := out.(*ListChainsResult)
		if len(page.Runs) == 0 {
			t.Fatal("empty page")
		}
		for _, data := range page.Runs {
			var run struct {
				ID              string
				StopDetail      string   `json:"stop_detail"`
				FieldsTruncated []string `json:"fields_truncated"`
			}
			if err := json.Unmarshal(data, &run); err != nil {
				t.Fatal(err)
			}
			if !utf8.ValidString(run.StopDetail) || len(run.StopDetail) > 4096 ||
				!reflect.DeepEqual(run.FieldsTruncated, []string{"stop_detail"}) {
				t.Fatalf("run %s lost its UTF-8 preview or truncation metadata", run.ID)
			}
			gotIDs = append(gotIDs, run.ID)
		}
		apiQuery := cloneURLValues(query)
		apiQuery.Set("limit", strconv.Itoa(len(page.Runs)))
		ref, err := client.doJSONObject(ctx, "GET", "/chains", apiQuery, nil, defaultMaxListResponseBytes)
		if err != nil {
			t.Fatal(err)
		}
		apiCursor, _ := ref["next_cursor"].(string)
		if page.NextCursor != apiCursor || page.HasMore != ref["has_more"] {
			t.Fatalf("MCP cursor %q, API cursor %q", page.NextCursor, apiCursor)
		}
		if !page.HasMore {
			break
		}
		if !page.Truncated || page.TruncatedReason != listTruncatedReason || page.NextCursor == "" {
			t.Fatalf("missing truncation metadata: %+v", page)
		}
		query.Set("cursor", page.NextCursor)
	}
	if !reflect.DeepEqual(gotIDs, ids) {
		t.Fatalf("pagination yielded %v, want %v", gotIDs, ids)
	}
	query.Del("cursor")
	query.Set("limit", "4")
	client.maxResponseBytes = 30000
	out, err := client.doBudgetedList(ctx, "/chains", query, "runs", listCursorChainCreatedID)
	if err != nil {
		t.Fatal(err)
	}
	shrunk := out.(*ListChainsResult)
	if len(shrunk.Runs) != 1 || !shrunk.HasMore || !shrunk.Truncated ||
		shrunk.TruncatedReason != listHTTPTruncatedReason || shrunk.NextCursor != "2026-12-04T09:00:00Z|whole-b" {
		t.Fatalf("unexpected upstream shrink result: %+v", shrunk)
	}
	client.maxResponseBytes = 0
	client.maxMCPFrameBytes = 4096
	query.Del("cursor")
	if _, err := client.doBudgetedList(ctx, "/chains", query, "runs", listCursorChainCreatedID); err == nil ||
		!strings.Contains(err.Error(), "first chain run") {
		t.Fatalf("expected explicit oversized run error, got %v", err)
	}
}

func TestChainSingleResponseBudget(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"run":{"stop_detail":%q}}`, strings.Repeat("<&>", 500))
	}))
	defer ts.Close()
	client, err := NewClient(ts.URL, "", ts.Client())
	if err != nil {
		t.Fatal(err)
	}
	client.maxMCPFrameBytes = 4096
	if _, err := client.chainObject(context.Background(), "GET", "/chains/large", nil, nil); !errors.Is(err, errResponseTooLarge) {
		t.Fatalf("expected frame size error, got %v", err)
	}
	client.maxResponseBytes = 500
	if _, err := client.chainObject(context.Background(), "GET", "/chains/large", nil, nil); !errors.Is(err, errResponseTooLarge) {
		t.Fatalf("expected upstream size error, got %v", err)
	}
}
