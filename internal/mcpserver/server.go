package mcpserver

import (
	"context"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const defaultServerVersion = "0.1.0"

// Options configures the quota-fleet MCP server.
type Options struct {
	APIURL     string
	Token      string
	HTTPClient *http.Client
	Version    string
}

// NewServer creates an MCP server wired to the quota-fleet HTTP API with the 19 tools defined in docs/07 §2-2 and docs/27-plan-dry-run.md.
func NewServer(opts Options) (*mcp.Server, error) {
	client, err := NewClient(opts.APIURL, opts.Token, opts.HTTPClient)
	if err != nil {
		return nil, err
	}
	return newServerWithClient(client, opts.Version), nil
}

// newServerWithClient builds the MCP server for client. It is the single place the
// 19 tools are registered, shared by the stdio and Streamable HTTP transports.
func newServerWithClient(client *Client, version string) *mcp.Server {
	version = strings.TrimSpace(version)
	if version == "" {
		version = defaultServerVersion
	}

	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "quota-fleet",
		Version: version,
	}, nil)

	registerTools(srv, client)
	return srv
}

func registerTools(srv *mcp.Server, client *Client) {
	registerChainReadTools(srv, client)
	registerChainWriteTools(srv, client)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "create_job",
		Description: "Create a new job in quota-fleet (POST /jobs). If Quota Gate holds the job (HTTP 202), returns a normal result with held=true, held_id, and reason.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in CreateJobInput) (*mcp.CallToolResult, any, error) {
		out, err := client.CreateJob(ctx, in)
		if err != nil {
			return nil, nil, err
		}
		return nil, out, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_jobs",
		Description: "List jobs filtered by status (required) and optional agent, host, title query (q), parent_id, cursor, limit, and desc (GET /jobs). Long text fields (>4 KiB, e.g. instructions, acceptance_criteria, result_text, last_error) are projected to a UTF-8 preview and listed in fields_truncated. Full job fields can be retrieved via get_job(id) when the full job's MCP JSON-RPC response fits within the default 16 MiB transport frame limit (approx. <=7.5 MiB plain text or <=1.2 MiB of HTML-escaped '<'/'>'/'&' across all fields due to dual structuredContent + text output) and the MCP client's 32 MiB HTTP response limit; larger jobs must be fetched directly via HTTP API GET /jobs/{id}. Pages are capped to the 14 MiB MCP frame budget (and retried with a smaller page size if the upstream HTTP response exceeds 64 MiB); when has_more=true or truncated=true, continue with next_cursor.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ListJobsInput) (*mcp.CallToolResult, any, error) {
		out, err := client.ListJobs(ctx, in)
		if err != nil {
			return nil, nil, err
		}
		return nil, out, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_job",
		Description: "Get full details of a job by ID, including instructions, acceptance_criteria, result_text, and last_error (GET /jobs/{id}). Subject to the MCP client's 32 MiB HTTP response limit and the MCP transport's default 16 MiB JSON-RPC frame limit (approx. <=7.5 MiB plain text or <=1.2 MiB of HTML-escaped '<'/'>'/'&' across all fields due to dual structuredContent + text output); jobs exceeding either limit must be retrieved directly via HTTP API GET /jobs/{id}.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in JobIDInput) (*mcp.CallToolResult, any, error) {
		out, err := client.GetJob(ctx, in.ID)
		if err != nil {
			return nil, nil, err
		}
		return nil, out, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "cancel_job",
		Description: "Cancel a job in draft, queued, or waiting status (POST /jobs/{id}/cancel). Running (claimed) jobs cannot be cancelled via MCP.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in CancelJobInput) (*mcp.CallToolResult, any, error) {
		out, err := client.CancelJob(ctx, in)
		if err != nil {
			return nil, nil, err
		}
		return nil, out, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "requeue_job",
		Description: "Requeue a failed or cancelled job back to queued status (POST /jobs/{id}/requeue).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in JobIDInput) (*mcp.CallToolResult, any, error) {
		out, err := client.RequeueJob(ctx, in.ID)
		if err != nil {
			return nil, nil, err
		}
		return nil, out, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "mark_delivered",
		Description: "Mark a completed or failed job as delivered after retrieving its results (POST /jobs/{id}/deliver).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in JobIDInput) (*mcp.CallToolResult, any, error) {
		out, err := client.MarkDelivered(ctx, in.ID)
		if err != nil {
			return nil, nil, err
		}
		return nil, out, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_held",
		Description: "List jobs held by Quota Gate with optional status, cursor, and limit (GET /gate/held). Long text fields (>4 KiB, e.g. payload.instructions, payload.acceptance_criteria, reason, snapshot_summary, last_error) are projected to a UTF-8 preview and listed in fields_truncated. No dedicated MCP detail tool exists for held jobs: retrieve full untruncated held-record fields (reason, snapshot_summary, last_error) and full payload directly via HTTP API GET /gate/held. Once released, get_job(id=released_job_id) (within the default 16 MiB MCP frame limit and MCP client's 32 MiB response limit; or direct HTTP API GET /jobs/{id} for larger jobs) only returns fields carried over from payload to the created job (e.g. payload.instructions, payload.acceptance_criteria), not held-record-specific fields (reason, snapshot_summary, or held last_error, which is cleared on release). When has_more=true or truncated=true, continue with next_cursor.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ListHeldInput) (*mcp.CallToolResult, any, error) {
		out, err := client.ListHeld(ctx, in)
		if err != nil {
			return nil, nil, err
		}
		return nil, out, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "release_held",
		Description: "Attempt to release a held job via immediate quota re-evaluation (POST /gate/held/{id}/release). Returns released=true with job_id on success, or released=false with reason if still blocked.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in HeldIDInput) (*mcp.CallToolResult, any, error) {
		out, err := client.ReleaseHeld(ctx, in.ID)
		if err != nil {
			return nil, nil, err
		}
		return nil, out, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "cancel_held",
		Description: "Cancel a held job so it will not be released (DELETE /gate/held/{id}).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in HeldIDInput) (*mcp.CallToolResult, any, error) {
		out, err := client.CancelHeld(ctx, in.ID)
		if err != nil {
			return nil, nil, err
		}
		return nil, out, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "gate_decisions",
		Description: "List recent Quota Gate decisions, optionally filtered by job_id, held_id, cursor, or limit (GET /gate/decisions). Long text fields (>4 KiB, e.g. reason) are projected to a UTF-8 preview and listed in fields_truncated. No dedicated MCP detail tool exists for gate decisions; retrieve full untruncated reason directly via HTTP API GET /gate/decisions. When has_more=true or truncated=true, continue with next_cursor.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in GateDecisionsInput) (*mcp.CallToolResult, any, error) {
		out, err := client.GateDecisions(ctx, in)
		if err != nil {
			return nil, nil, err
		}
		return nil, out, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_deliveries",
		Description: "List job deliveries filtered by status (undelivered, delivered, or all), cursor, and optional limit (GET /deliveries). Long text fields (>4 KiB, e.g. instructions, acceptance_criteria, result_text, last_error) are projected to a UTF-8 preview and listed in fields_truncated. Full job fields can be retrieved via get_job(id) when the full job's MCP JSON-RPC response fits within the default 16 MiB transport frame limit (approx. <=7.5 MiB plain text or <=1.2 MiB of HTML-escaped '<'/'>'/'&' across all fields due to dual structuredContent + text output) and the MCP client's 32 MiB HTTP response limit; larger jobs must be fetched directly via HTTP API GET /jobs/{id}. When has_more=true or truncated=true, continue with next_cursor.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ListDeliveriesInput) (*mcp.CallToolResult, any, error) {
		out, err := client.ListDeliveries(ctx, in)
		if err != nil {
			return nil, nil, err
		}
		return nil, out, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "fleet_status",
		Description: "Get fleet summary including instance_id, per-status job counts, and total job count (GET /status).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ FleetStatusInput) (*mcp.CallToolResult, any, error) {
		out, err := client.FleetStatus(ctx)
		if err != nil {
			return nil, nil, err
		}
		return nil, out, nil
	})

	registerExplainJob(srv, client)
	registerPlanDryRun(srv, client)

	mcp.AddTool(srv, &mcp.Tool{
		Name: "get_meta",
		Description: "Get read-only fleet metadata from GET /meta/readonly (sharing GET /meta metadata generation without persisting cooldown recovery to the database): " +
			"configured hosts, agents, per-host models, pools, pool_rules, per-pool quota summaries (status, remaining percentages, reset times including *_approx flags, measured_at, unmeasured, service_stale, short_applicable, short_window_disabled, active cooldown), " +
			"gate_mode, selector_mode, evaluator_mode, review_gate, and caller scopes. " +
			"Do not treat missing fields, null, unknown, unmeasured, service_stale, or short_applicable=false as healthy or 100% remaining. " +
			"Because this read-only endpoint does not persist cooldown recovery, an in-window cooldown may reappear on a subsequent read if the snapshot becomes stale or missing before another path persists recovery.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ GetMetaInput) (*mcp.CallToolResult, any, error) {
		out, err := client.GetMeta(ctx)
		if err != nil {
			return nil, nil, err
		}
		return nil, out, nil
	})
}
