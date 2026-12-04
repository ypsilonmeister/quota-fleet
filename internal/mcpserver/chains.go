package mcpserver

import (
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
		Description: "Get a chain run with its full step history, notifications, and available resume information. " +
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
		if status != http.StatusOK {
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
