package runtime

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/chain"
)

type grantStub struct {
	tokens, pages atomic.Int32
	tokenStatus   int
	list          func(page string) (int, string)
	block         chan struct{} // when set, listing waits for it or the request context
	now           time.Time
}

func newGrantStub(t *testing.T) (*PublishInstallationGrants, *grantStub) {
	t.Helper()
	s := &grantStub{tokenStatus: http.StatusCreated, now: time.Unix(1_000_000, 0)}
	s.list = func(string) (int, string) { return 200, repoList(1, "Owner/Repo", "R_1") }
	g := NewPublishInstallationGrants(publishConfig(t))
	g.now = func() time.Time { return s.now }
	g.client.http.Transport = publishRoundTripper(func(r *http.Request) (*http.Response, error) {
		respond := func(status int, body string) (*http.Response, error) {
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		}
		switch r.URL.Path {
		case "/app/installations/1/access_tokens":
			b, _ := io.ReadAll(r.Body)
			if string(b) != `{"permissions":{"metadata":"read"}}` {
				t.Errorf("token request: %s", b)
			}
			s.tokens.Add(1)
			return respond(s.tokenStatus, `{"token":"list-token"}`)
		case "/installation/repositories":
			if r.Method != http.MethodGet || r.URL.Host != "api.github.com" || r.Header.Get("Authorization") != "Bearer list-token" {
				t.Errorf("list request: %s %s", r.Method, r.URL)
			}
			s.pages.Add(1)
			if s.block != nil {
				select {
				case <-s.block:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
			}
			return respond(s.list(r.URL.Query().Get("page")))
		}
		t.Errorf("unexpected path %s", r.URL.Path)
		return respond(404, `{}`)
	})
	return g, s
}

func repoList(total int, pairs ...string) string {
	var items []string
	for i := 0; i < len(pairs); i += 2 {
		items = append(items, fmt.Sprintf(`{"full_name":%q,"node_id":%q}`, pairs[i], pairs[i+1]))
	}
	return fmt.Sprintf(`{"total_count":%d,"repositories":[%s]}`, total, strings.Join(items, ","))
}

func checkGrant(t *testing.T, g *PublishInstallationGrants, repo string, status chain.PublishGrantStatus, id string) {
	t.Helper()
	if got := g.ResolvePublishRepo(context.Background(), repo); got.Status != status || got.RepoID != id {
		t.Fatalf("%s: %+v, want %d %q", repo, got, status, id)
	}
}

func TestPublishGrantPagesAndCase(t *testing.T) {
	g, s := newGrantStub(t)
	s.list = func(page string) (int, string) {
		var pairs []string
		first, last := 0, 100
		if page == "2" {
			first, last = 100, 150
		}
		for i := first; i < last; i++ {
			pairs = append(pairs, fmt.Sprintf("Owner/R%d", i), fmt.Sprintf("N%d", i))
		}
		return 200, repoList(150, pairs...)
	}
	checkGrant(t, g, "owner/r149", chain.PublishGrantOK, "N149")
	checkGrant(t, g, "OWNER/R0", chain.PublishGrantOK, "N0")
	if s.tokens.Load() != 1 || s.pages.Load() != 2 {
		t.Fatalf("tokens=%d pages=%d", s.tokens.Load(), s.pages.Load())
	}
}

func TestPublishGrantUnavailableResponses(t *testing.T) {
	for _, status := range []int{401, 403, 500} {
		g, s := newGrantStub(t)
		s.tokenStatus = status
		checkGrant(t, g, "owner/repo", chain.PublishGrantUnavailable, "")
	}
	for name, list := range map[string]func(string) (int, string){
		"5xx":      func(string) (int, string) { return 500, `{}` },
		"429":      func(string) (int, string) { return 429, `{}` },
		"json":     func(string) (int, string) { return 200, `{` },
		"no total": func(string) (int, string) { return 200, `{"repositories":[]}` },
		"no node":  func(string) (int, string) { return 200, repoList(1, "owner/repo", "") },
		"short": func(p string) (int, string) {
			if p == "1" {
				return 200, repoList(2, "owner/repo", "R")
			}
			return 200, repoList(2)
		},
		"too many": func(string) (int, string) { return 200, repoList(1001, "owner/repo", "R") },
		"total changes": func(p string) (int, string) {
			if p == "1" {
				return 200, repoList(3, "owner/a", "A")
			}
			return 200, repoList(2, "owner/b", "B")
		},
		"duplicate name": func(string) (int, string) { return 200, repoList(2, "owner/repo", "R", "Owner/Repo", "R2") },
		"page limit": func(p string) (int, string) {
			return 200, repoList(11, "owner/r"+p, "R")
		},
	} {
		t.Run(name, func(t *testing.T) {
			g, s := newGrantStub(t)
			s.list = list
			checkGrant(t, g, "owner/repo", chain.PublishGrantUnavailable, "")
		})
	}
}

func TestPublishGrantCache(t *testing.T) {
	g, s := newGrantStub(t)
	advance := func(d time.Duration) { s.now = s.now.Add(d) }
	fetches := func(want int32) {
		t.Helper()
		if got := s.tokens.Load(); got != want {
			t.Fatalf("fetches = %d, want %d", got, want)
		}
	}
	checkGrant(t, g, "owner/repo", chain.PublishGrantOK, "R_1")
	advance(9 * time.Second)
	checkGrant(t, g, "owner/new", chain.PublishGrantNotInstalled, "")
	checkGrant(t, g, "owner/repo", chain.PublishGrantOK, "R_1")
	fetches(1)
	// A repository missing from a list older than 10s triggers a refresh.
	s.list = func(string) (int, string) { return 200, repoList(2, "owner/repo", "R_1", "owner/new", "R_2") }
	advance(time.Second)
	checkGrant(t, g, "owner/new", chain.PublishGrantOK, "R_2")
	fetches(2)

	// A failed refresh keeps a list within its TTL for the repositories on it only.
	s.list = func(string) (int, string) { return 500, `{}` }
	advance(11 * time.Second)
	checkGrant(t, g, "owner/third", chain.PublishGrantUnavailable, "")
	checkGrant(t, g, "owner/repo", chain.PublishGrantOK, "R_1")
	fetches(3)
	// After the TTL the old list is not used; failures are held for 5s.
	advance(time.Minute)
	checkGrant(t, g, "owner/repo", chain.PublishGrantUnavailable, "")
	advance(4 * time.Second)
	checkGrant(t, g, "owner/repo", chain.PublishGrantUnavailable, "")
	fetches(4)
	advance(time.Second)
	s.list = func(string) (int, string) { return 200, repoList(0) }
	checkGrant(t, g, "owner/repo", chain.PublishGrantNotInstalled, "")
	fetches(5)
}

func TestPublishGrantSharedFetch(t *testing.T) {
	for _, status := range []int{200, 500} {
		g, s := newGrantStub(t)
		s.block = make(chan struct{})
		s.list = func(string) (int, string) { return status, repoList(1, "owner/repo", "R_1") }
		results := make(chan chain.PublishGrant, 8)
		var started sync.WaitGroup
		started.Add(8)
		for range 8 {
			go func() {
				started.Done()
				results <- g.ResolvePublishRepo(context.Background(), "owner/repo")
			}()
		}
		started.Wait()

		// A cancelled waiter leaves at once and does not stop the shared fetch.
		ctx, cancel := context.WithCancel(context.Background())
		cancelled := make(chan chain.PublishGrant)
		go func() { cancelled <- g.ResolvePublishRepo(ctx, "owner/repo") }()
		cancel()
		if got := <-cancelled; got.Status != chain.PublishGrantUnavailable {
			t.Fatalf("cancelled waiter: %+v", got)
		}
		close(s.block)

		want := chain.PublishGrantOK
		if status != 200 {
			want = chain.PublishGrantUnavailable
		}
		for range 8 {
			if got := <-results; got.Status != want {
				t.Fatalf("waiter: %+v, want %d", got, want)
			}
		}
		if s.tokens.Load() != 1 {
			t.Fatalf("fetches = %d", s.tokens.Load())
		}
	}
}

func TestPublishGrantFetchDeadline(t *testing.T) {
	g, s := newGrantStub(t)
	s.block = make(chan struct{})
	g.timeout = 50 * time.Millisecond
	checkGrant(t, g, "owner/repo", chain.PublishGrantUnavailable, "")
}
