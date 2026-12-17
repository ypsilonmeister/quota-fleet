package runtime

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/ypsilonmeister/quota-fleet/internal/api"
	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/mcpserver"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

type chainMCPBearerTransport struct {
	token string
}

func (b chainMCPBearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	cloned.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(cloned)
}

func connectChainMCP(t *testing.T, ctx context.Context, endpoint string, transport, token string) *mcp.ClientSession {
	t.Helper()
	var tr mcp.Transport
	switch transport {
	case "stdio":
		srv, err := mcpserver.NewServer(mcpserver.Options{APIURL: endpoint, Token: token})
		if err != nil {
			t.Fatal(err)
		}
		clientConn, serverConn := net.Pipe()
		t.Cleanup(func() { _ = clientConn.Close(); _ = serverConn.Close() })
		done := make(chan error, 1)
		go func() {
			done <- srv.Run(ctx, &mcp.IOTransport{Reader: serverConn, Writer: serverConn})
		}()
		t.Cleanup(func() {
			_ = clientConn.Close()
			<-done
		})
		tr = &mcp.IOTransport{Reader: clientConn, Writer: clientConn}
	case "streamable-http":
		tr = &mcp.StreamableClientTransport{Endpoint: endpoint + "/mcp",
			HTTPClient: &http.Client{Transport: chainMCPBearerTransport{token}}}
	default:
		t.Fatalf("unknown transport %s", transport)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "chain-test", Version: "1"}, nil)
	session, err := client.Connect(ctx, tr, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func callChainMCP[T any](t *testing.T, ctx context.Context, session *mcp.ClientSession, name string, args any) T {
	t.Helper()
	var out T
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("%s: %s", name, res.Content[0].(*mcp.TextContent).Text)
	}
	data, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestChainMCPDrivesV2Runs(t *testing.T) {
	cfg := publishConfig(t)
	cfg.API.Tokens[0].Scopes = append(cfg.API.Tokens[0].Scopes, config.ScopeRead)
	for _, transport := range []string{"stdio", "streamable-http"} {
		t.Run(transport, func(t *testing.T) {
			e := newChainEnv(t, config.GateModeEnforce)
			ts := httptest.NewServer(api.NewServer(e.st, api.Options{
				PublishGrants: &resumeEnv{grant: chain.PublishGrant{Status: chain.PublishGrantOK, RepoID: "repo-node"}},
				Config:        cfg, Tokens: cfg.API.Tokens, GateMode: e.gateMode, Pools: e.pools,
				Now: e.nowFn, SnapshotLoader: e.snap.load, Logger: discardLogger(),
				MCPHandler: func(next http.Handler) http.Handler { return mcpserver.NewHTTPHandler(next, nil) },
			}).Handler())
			t.Cleanup(ts.Close)
			token := cfg.API.Tokens[0].Token
			session := connectChainMCP(t, e.ctx, ts.URL, transport, token)
			tools, err := session.ListTools(e.ctx, nil)
			if err != nil || len(tools.Tools) != 18 {
				t.Fatalf("tools/list failed: %v, %v", tools, err)
			}

			register := func(key string, held bool) api.ChainDetailResponse {
				t.Helper()
				e.snap.set(held)
				def := e.definition(key, 3, "codex")
				def.Version, def.PublishRepo = 2, publishRepo
				def.Steps.Implement.Instructions = "{{publish_target.path}} {{publish_target.nonce}}"
				def.Steps.Review.Instructions += " {{publish.repo}} {{publish.pr}}"
				def.Steps.Publish = &chain.StepTemplate{Action: "gh_pr_ready"}
				data, _, err := def.CanonicalJSON()
				if err != nil {
					t.Fatal(err)
				}
				input := map[string]json.RawMessage{"definition": json.RawMessage(data)}
				first := callChainMCP[api.ChainDetailResponse](t, e.ctx, session, "create_chain", input)
				again := callChainMCP[api.ChainDetailResponse](t, e.ctx, session, "create_chain", input)
				if !*first.Created || *again.Created || again.Run.ID != first.Run.ID || len(again.Steps) != 1 {
					t.Fatalf("resend changed registration: %+v / %+v", first, again)
				}
				return first
			}
			inspect := func(id string) api.ChainDetailResponse {
				t.Helper()
				detail := callChainMCP[api.ChainDetailResponse](t, e.ctx, session, "get_chain", map[string]string{"id": id})
				req, err := http.NewRequestWithContext(e.ctx, "GET", ts.URL+"/chains/"+id, nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+token)
				resp, err := ts.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				var ref api.ChainDetailResponse
				if err := json.NewDecoder(resp.Body).Decode(&ref); err != nil || resp.StatusCode != 200 || !reflect.DeepEqual(ref, detail) {
					t.Fatalf("MCP detail differs from API: HTTP %d %v", resp.StatusCode, err)
				}
				list := callChainMCP[api.ListChainsResponse](t, e.ctx, session, "list_chains", map[string]string{"status": detail.Run.Status})
				for _, run := range list.Runs {
					if run.ID == id {
						if run.CurrentStep == nil || run.CurrentSeq != run.CurrentStep.Seq ||
							!reflect.DeepEqual(*run.CurrentStep, detail.Steps[run.CurrentSeq-1]) {
							t.Fatalf("list current step differs from detail: %+v / %+v", run.CurrentStep, detail.Steps)
						}
						return detail
					}
				}
				t.Fatalf("run %s missing from list", id)
				return api.ChainDetailResponse{}
			}
			runPublish := func(r *store.ChainRun, wrongHead, cancelDuringPublish bool) api.ChainDetailResponse {
				t.Helper()
				capturePublishTarget(e, r, 17)
				e.sweep()
				capturePublishReview(e, r, 17, "ok_to_merge")
				e.sweep()
				stub := &githubPublishStub{
					Read: func(query int) string {
						head := testCommit
						if wrongHead {
							head = strings.Repeat("a", 40)
						}
						return publishObservation("repo-node", head, query == 1)
					},
					Mutate: func() (string, error) {
						if cancelDuringPublish {
							cancelled := callChainMCP[api.CancelChainResponse](t, e.ctx, session, "cancel_chain", map[string]string{"id": r.ID})
							if cancelled.Run.Status != "cancelled" || !strings.Contains(cancelled.Warning, "may become ready") {
								t.Fatalf("publish race warning: %+v", cancelled)
							}
						}
						return mutationSuccess, nil
					},
				}
				installGitHubStub(e, stub, cfg)
				if err := e.drv.publishOnce(e.ctx); err != nil {
					t.Fatal(err)
				}
				if (wrongHead && stub.Mutations != 0) || (!wrongHead && stub.Mutations != 1) {
					t.Fatalf("GitHub stub mutation count: %d", stub.Mutations)
				}
				return inspect(r.ID)
			}

			success := register("success", true)
			if success.Steps[0].HeldStatus != "held" || success.Run.Status != "running" {
				t.Fatalf("initial hold: %+v", success)
			}
			e.snap.set(false)
			released, err := e.gateChecker().ReleaseByID(e.ctx, success.Steps[0].HeldID)
			if err != nil || !released.Released {
				t.Fatalf("release: %+v %v", released, err)
			}
			step := inspect(success.Run.ID).Steps[0]
			if step.JobID == nil || *step.JobID != released.Job.ID || step.HeldStatus != "released" ||
				step.HeldID != success.Steps[0].HeldID {
				t.Fatalf("released step lost job or hold: %+v", step)
			}
			for _, tc := range []struct {
				id, status, state string
				mismatch, cancel  bool
			}{
				{success.Run.ID, "completed", "completed", false, false},
				{register("mismatch", false).Run.ID, "stopped", "stopped", true, false},
				{register("publish-race", false).Run.ID, "cancelled", "cancelled", false, true},
			} {
				detail := runPublish(e.run(tc.id), tc.mismatch, tc.cancel)
				pub := detail.Steps[detail.Run.CurrentSeq-1].Publish
				if detail.Run.Status != tc.status || pub == nil || pub.State != tc.state || pub.ExpectedSHA != testCommit ||
					(!tc.mismatch && (pub.ObservedSHA != testCommit || pub.ObservedDraft == nil || *pub.ObservedDraft)) ||
					(tc.mismatch && detail.Run.StopReason != "publish_precondition_failed") {
					t.Fatalf("run=%+v publish=%+v", detail.Run, pub)
				}
			}
			held := register("cancel-held", true)
			cancelled := callChainMCP[api.CancelChainResponse](t, e.ctx, session, "cancel_chain", map[string]string{"id": held.Run.ID})
			if cancelled.CancelledHeldID != held.Steps[0].HeldID || inspect(held.Run.ID).Steps[0].HeldStatus != "cancelled" {
				t.Fatalf("held cancellation: %+v", cancelled)
			}
		})
	}
}
