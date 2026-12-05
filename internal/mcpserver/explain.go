package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ypsilonmeister/quota-fleet/internal/jobexplain"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

type ExplainJobInput struct {
	JobID  *int64
	HeldID *string
}

// Read the wire arguments directly so validation preserves int64 precision and
// returns fixed messages even when an invalid argument contains private data.
func registerExplainJob(srv *mcp.Server, client *Client) {
	srv.AddTool(&mcp.Tool{
		Name:        "explain_job",
		Description: "Read the current state, blockers, unknowns, and separate Gate history for one job or held job.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		InputSchema: json.RawMessage(`{
   "type":"object",
   "properties":{
    "job_id":{"type":"integer","minimum":1,"description":"Positive int64 job ID"},
    "held_id":{"type":"string","description":"Held ID in held-[0-9a-f]{16} format"}
   },
   "oneOf":[{"required":["job_id"]},{"required":["held_id"]}],
   "additionalProperties":false
  }`),
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args map[string]json.RawMessage
		var in ExplainJobInput
		if json.Unmarshal(req.Params.Arguments, &args) == nil && len(args) == 1 {
			if id, ok := jobexplain.ParseJobID(string(args["job_id"])); ok {
				in.JobID = &id
			}
			var held string
			if json.Unmarshal(args["held_id"], &held) == nil && jobexplain.ValidHeldID(held) {
				in.HeldID = &held
			}
		}
		result := &mcp.CallToolResult{}
		out, err := client.ExplainJob(ctx, in)
		if err != nil {
			result.SetError(err)
			return result, nil
		}
		raw, err := json.Marshal(out)
		if err != nil {
			result.SetError(errors.New("invalid Explain response"))
			return result, nil
		}
		if mcpWireFrameBytes(raw) > client.effectiveMCPFrameBudget() {
			result.SetError(errors.New("Explain response exceeds MCP frame budget"))
			return result, nil
		}
		result.StructuredContent = json.RawMessage(raw)
		result.Content = []mcp.Content{&mcp.TextContent{Text: string(raw)}}
		return result, nil
	})
}

// ExplainJob is the shared CLI and MCP client for the read-only diagnostic.
func (c *Client) ExplainJob(ctx context.Context, in ExplainJobInput) (*store.ExplainResult, error) {
	var segments []string
	switch {
	case in.JobID != nil && *in.JobID > 0 && in.HeldID == nil:
		segments = []string{"jobs", strconv.FormatInt(*in.JobID, 10), "explain"}
	case in.HeldID != nil && jobexplain.ValidHeldID(*in.HeldID) && in.JobID == nil:
		segments = []string{"gate", "held", *in.HeldID, "explain"}
	default:
		return nil, errors.New("explain_invalid_target")
	}
	u, err := url.Parse(c.baseURL)
	if err != nil || u.User != nil || u.Opaque != "" || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("invalid base URL for Explain")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.JoinPath(segments...).String(), nil)
	if err != nil {
		return nil, errors.New("failed to build Explain request")
	}
	req.Header.Set("Accept", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	client := *c.httpClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := client.Do(req)
	if err != nil {
		return nil, errors.New("failed to reach Explain endpoint")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, explainAPIError(res)
	}
	var out *store.ExplainResult
	limit := c.effectiveResponseLimit(defaultMaxSingleResponseBytes)
	dec := json.NewDecoder(&maxBytesReader{r: res.Body, remain: limit})
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil || ensureJSONEOF(dec) != nil ||
		out == nil || out.SchemaVersion != 1 || out.ObservedAt.IsZero() {
		return nil, errors.New("invalid Explain response")
	}
	return out, nil
}

func explainAPIError(res *http.Response) error {
	msg := safeStatusMessage(res.StatusCode)
	switch {
	case res.StatusCode >= 300 && res.StatusCode < 400:
		msg = "redirect not allowed for Explain"
	case res.StatusCode == http.StatusNotFound:
		msg = "failed to retrieve Explain diagnostic"
		media, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
		if media != "application/json" {
			msg = "explain_unsupported"
		} else {
			var body struct {
				Code string `json:"code"`
			}
			raw, err := io.ReadAll(io.LimitReader(res.Body, maxErrorResponseBytes+1))
			if err == nil && len(raw) <= maxErrorResponseBytes && json.Unmarshal(raw, &body) == nil &&
				body.Code == jobexplain.TargetNotFound {
				msg = jobexplain.TargetNotFound
			}
		}
	}
	return &APIError{StatusCode: res.StatusCode, Message: msg}
}
