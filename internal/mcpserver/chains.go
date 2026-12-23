package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type chainIDInput struct {
	ID string `json:"id" jsonschema:"Chain run ID"`
}

type listChainsInput struct {
	Status string `json:"status,omitempty" jsonschema:"Filter by running, completed, stopped, or cancelled"`
	Scope  string `json:"scope,omitempty" jsonschema:"Filter by scope (exact match)"`
	Cursor string `json:"cursor,omitempty" jsonschema:"Opaque next_cursor from the previous page"`
	Limit  *int   `json:"limit,omitempty" jsonschema:"Positive page size (default 50, maximum 200)"`
	// AwaitingApproval keeps only runs waiting for a person (docs/29).
	AwaitingApproval bool `json:"awaiting_approval,omitempty" jsonschema:"Only runs waiting for a human approval"`
}

type decideChainApprovalInput struct {
	ID       string `json:"id" jsonschema:"Chain run ID"`
	Seq      int    `json:"seq" jsonschema:"seq of the pending approval"`
	Decision string `json:"decision" jsonschema:"approve or reject"`
	Comment  string `json:"comment,omitempty" jsonschema:"Required to reject; passed to the next fix step"`
}

// ListChainsResult is a bounded page of chain runs and their current steps.
type ListChainsResult struct {
	Runs            []json.RawMessage `json:"runs"`
	NextCursor      string            `json:"next_cursor,omitempty"`
	HasMore         bool              `json:"has_more"`
	Truncated       bool              `json:"truncated,omitempty"`
	TruncatedReason string            `json:"truncated_reason,omitempty"`
}

func registerChainReadTools(srv *mcp.Server, client *Client) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "get_chain",
		Description: "Get a chain run with its full step history, notifications, model_selection (why each model was chosen), and available resume information. " +
			"Use GET /chains/{id} directly if the result exceeds the MCP response limit.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in chainIDInput) (*mcp.CallToolResult, any, error) {
		path, err := chainPath(in.ID)
		if err != nil {
			return nil, nil, err
		}
		out, err := client.chainObject(ctx, http.MethodGet, path, nil, nil)
		if errors.Is(err, errResponseTooLarge) {
			err = fmt.Errorf("%w. Fetch the full run directly with GET /chains/{id}", err)
		}
		return nil, out, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name: "list_chains",
		Description: "List chain runs with their current steps, optionally filtered by status or scope. " +
			"Long fields are previewed and named in fields_truncated. Use next_cursor with the same filters when has_more is true.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in listChainsInput) (*mcp.CallToolResult, any, error) {
		query := url.Values{"include_current_step": {"true"}}
		if in.Status != "" {
			query.Set("status", in.Status)
		}
		if in.AwaitingApproval {
			query.Set("awaiting_approval", "true")
		}
		if in.Scope != "" {
			query.Set("scope", in.Scope)
		}
		if in.Cursor != "" {
			query.Set("cursor", in.Cursor)
		}
		if in.Limit != nil {
			if *in.Limit <= 0 {
				return nil, nil, errors.New("limit must be a positive integer")
			}
			query.Set("limit", strconv.Itoa(*in.Limit))
		}
		out, err := client.doBudgetedList(ctx, "/chains", query, "runs", listCursorChainCreatedID)
		return nil, out, err
	})
}

func chainPath(id string) (string, error) {
	if id == "" || id == "." || id == ".." {
		return "", errors.New("id must be a chain run ID")
	}
	return "/chains/" + url.PathEscape(id), nil
}

func (c *Client) chainObject(ctx context.Context, method, path string, query url.Values, body any) (json.RawMessage, error) {
	var out map[string]json.RawMessage
	err := c.doJSON(ctx, method, path, query, body, defaultMaxSingleResponseBytes, func(status int, r io.Reader) error {
		if status != http.StatusOK && !(method == http.MethodPost && path == "/chains" && status == http.StatusCreated) {
			return c.parseAPIError(status, nil)
		}
		return decodeJSONStream(r, &out)
	}, nil)
	if err != nil {
		return nil, err
	}
	if out == nil {
		return nil, errors.New("expected a JSON object from the chain API")
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	if size, limit := mcpWireFrameBytes(raw), c.effectiveMCPFrameBudget(); size > limit {
		return nil, fmt.Errorf("%w: chain response requires %d wire bytes (MCP budget %d)", errResponseTooLarge, size, limit)
	}
	return raw, nil
}

type cancelChainInput struct {
	ID        string `json:"id" jsonschema:"Chain run ID"`
	Reason    string `json:"reason,omitempty" jsonschema:"Reason for cancelling"`
	LastError string `json:"last_error,omitempty" jsonschema:"Compatibility reason field, takes precedence over reason"`
}

func registerChainWriteTools(srv *mcp.Server, client *Client) {
	// Forward the inner JSON value exactly as supplied. Typed tool schema processing
	// can re-encode arguments before the API checks their byte size and version.
	srv.AddTool(&mcp.Tool{
		Name: "create_chain",
		Description: "Register a v2 chain using the same definition as POST /chains. " +
			"Reuse definition.request_id for resends. The first step may be queued or held. " +
			"With chains.model_selection.mode apply, a step may omit agent/model and may set weight (light|standard|heavy).",
		InputSchema: json.RawMessage(`{"type":"object","required":["definition"],"properties":{
			"definition":{"type":"object","description":"The v2 JSON definition accepted by POST /chains"}
		}}`),
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var in struct {
			Definition json.RawMessage `json:"definition"`
		}
		res := &mcp.CallToolResult{}
		if err := json.Unmarshal(req.Params.Arguments, &in); err != nil ||
			!bytes.HasPrefix(bytes.TrimSpace(in.Definition), []byte("{")) {
			res.SetError(errors.New("definition must be a JSON object"))
			return res, nil
		}
		query := url.Values{"require_definition_version": {"2"}}
		out, err := client.chainObject(ctx, http.MethodPost, "/chains", query, in.Definition)
		if err != nil {
			res.SetError(chainWriteError(err, "Retry with the same definition.request_id or check the run with read access"))
			return res, nil
		}
		res.StructuredContent = out
		res.Content = []mcp.Content{&mcp.TextContent{Text: string(out)}}
		return res, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name: "decide_chain_approval",
		Description: "Record a person's approval or rejection of a chain approval step. It needs the approve scope " +
			"and a token other than the one that registered the run. Call it only when the person asked for this decision.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in decideChainApprovalInput) (*mcp.CallToolResult, any, error) {
		path, err := chainPath(in.ID)
		if err != nil {
			return nil, nil, err
		}
		body := map[string]any{"seq": in.Seq, "decision": in.Decision, "comment": in.Comment}
		out, err := client.chainObject(ctx, http.MethodPost, path+"/approval", nil, body)
		return nil, out, chainWriteError(err, "Retry with the same arguments or use get_chain with read access")
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name: "cancel_chain",
		Description: "Cancel a chain run as its registering token or with operate scope. " +
			"The response reports any job still running or publish action that may continue.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in cancelChainInput) (*mcp.CallToolResult, any, error) {
		path, err := chainPath(in.ID)
		if err != nil {
			return nil, nil, err
		}
		body := map[string]string{"reason": in.Reason, "last_error": in.LastError}
		out, err := client.chainObject(ctx, http.MethodPost, path+"/cancel", nil, body)
		return nil, out, chainWriteError(err, "Retry cancellation with the same id or use get_chain with read access")
	})
}

func chainWriteError(err error, recovery string) error {
	var apiErr *APIError
	if err == nil || (errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode < 500) {
		return err
	}
	return fmt.Errorf("%w. The operation may have taken effect. %s", err, recovery)
}
