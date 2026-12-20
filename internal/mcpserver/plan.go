package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

type PlanDryRunInput struct {
	Candidates   []store.PlanCandidateInput `json:"candidates,omitempty"`
	HistoryLimit *int                       `json:"history_limit,omitempty"`
}

func registerPlanDryRun(srv *mcp.Server, client *Client) {
	srv.AddTool(&mcp.Tool{
		Name:        "plan_dry_run",
		Description: "Read-only forecast from current queued/waiting/claimed/held state, quota observations, historical durations, and optional candidate admission dry-run.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		InputSchema: json.RawMessage(`{
   "type":"object",
   "properties":{
    "candidates":{
     "type":"array",
     "maxItems":20,
     "items":{
      "type":"object",
      "properties":{
       "role":{"type":"string"},
       "weight":{"type":"string"},
       "agent":{"type":"string"},
       "model":{"type":"string"},
       "pool":{"type":"string"},
       "alt_pools":{"type":"array","items":{"type":"string"},"maxItems":16},
       "effort":{"type":"string"},
       "host":{"type":"string"},
       "parent_id":{"type":"integer","minimum":1},
       "session_id":{"type":"string"}
      },
      "additionalProperties":false
     }
    },
    "history_limit":{"type":"integer","minimum":1,"maximum":1000}
   },
   "additionalProperties":false
  }`),
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var in PlanDryRunInput
		if len(req.Params.Arguments) > 0 {
			dec := json.NewDecoder(bytes.NewReader(req.Params.Arguments))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&in); err != nil {
				result := &mcp.CallToolResult{}
				result.SetError(errors.New("plan_invalid_input"))
				return result, nil
			}
		}
		result := &mcp.CallToolResult{}
		out, err := client.PlanDryRun(ctx, in)
		if err != nil {
			result.SetError(err)
			return result, nil
		}
		raw, err := json.Marshal(out)
		if err != nil {
			result.SetError(errors.New("invalid Plan response"))
			return result, nil
		}
		if mcpWireFrameBytes(raw) > client.effectiveMCPFrameBudget() {
			result.SetError(errors.New("Plan response exceeds MCP frame budget"))
			return result, nil
		}
		result.StructuredContent = json.RawMessage(raw)
		result.Content = []mcp.Content{&mcp.TextContent{Text: string(raw)}}
		return result, nil
	})
}

// PlanDryRun is the shared CLI and MCP client for GET/POST /plan/dry-run.
func (c *Client) PlanDryRun(ctx context.Context, in PlanDryRunInput) (*store.PlanResult, error) {
	u, err := url.Parse(c.baseURL)
	if err != nil || u.User != nil || u.Opaque != "" || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("invalid base URL for Plan")
	}
	endpoint := u.JoinPath("plan", "dry-run")

	var req *http.Request
	if len(in.Candidates) > 0 {
		body, err := json.Marshal(in)
		if err != nil {
			return nil, errors.New("plan_invalid_input")
		}
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(body))
		if err != nil {
			return nil, errors.New("failed to build Plan request")
		}
		req.Header.Set("Content-Type", "application/json")
	} else {
		if in.HistoryLimit != nil {
			q := endpoint.Query()
			q.Set("history_limit", strconv.Itoa(*in.HistoryLimit))
			endpoint.RawQuery = q.Encode()
		}
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
		if err != nil {
			return nil, errors.New("failed to build Plan request")
		}
	}
	req.Header.Set("Accept", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}

	client := *c.httpClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := client.Do(req)
	if err != nil {
		return nil, errors.New("failed to reach Plan endpoint")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, planAPIError(res)
	}

	var out *store.PlanResult
	limit := c.effectiveResponseLimit(defaultMaxSingleResponseBytes)
	dec := json.NewDecoder(&maxBytesReader{r: res.Body, remain: limit})
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil || ensureJSONEOF(dec) != nil ||
		out == nil || out.SchemaVersion != 1 || out.ObservedAt.IsZero() {
		return nil, errors.New("invalid Plan response")
	}
	return out, nil
}

func planAPIError(res *http.Response) error {
	msg := safeStatusMessage(res.StatusCode)
	switch {
	case res.StatusCode >= 300 && res.StatusCode < 400:
		msg = "redirect not allowed for Plan"
	case res.StatusCode == http.StatusNotFound:
		msg = "failed to retrieve Plan diagnostic"
		media, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
		if media != "application/json" {
			msg = "plan_unsupported"
		}
	case res.StatusCode == http.StatusBadRequest:
		var body struct {
			Code string `json:"code"`
		}
		raw, err := io.ReadAll(io.LimitReader(res.Body, maxErrorResponseBytes+1))
		if err == nil && len(raw) <= maxErrorResponseBytes && json.Unmarshal(raw, &body) == nil &&
			body.Code == "plan_invalid_input" {
			msg = "plan_invalid_input"
		}
	case res.StatusCode == http.StatusInternalServerError:
		var body struct {
			Code string `json:"code"`
		}
		raw, err := io.ReadAll(io.LimitReader(res.Body, maxErrorResponseBytes+1))
		if err == nil && len(raw) <= maxErrorResponseBytes && json.Unmarshal(raw, &body) == nil &&
			body.Code == "plan_failed" {
			msg = "plan_failed"
		}
	}
	return &APIError{StatusCode: res.StatusCode, Message: msg}
}
