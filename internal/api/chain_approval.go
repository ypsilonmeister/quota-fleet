package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"
	"unicode/utf8"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Human approval of chain runs (docs/29).

const approverUnavailableMessage = "approver_unavailable: no configured token with the approve scope other than the run owner; " +
	"add one and restart serve, or register with another token"

// ChainApprovalDTO is one entry of the approval history.
type ChainApprovalDTO struct {
	Gate        string     `json:"gate"`
	Seq         int        `json:"seq"`
	Round       int        `json:"round"`
	State       string     `json:"state"`
	Comment     string     `json:"comment,omitempty"`
	DecidedBy   string     `json:"decided_by,omitempty"`
	RequestedAt time.Time  `json:"requested_at"`
	DecidedAt   *time.Time `json:"decided_at,omitempty"`
}

// ChainPendingApprovalDTO is the approval a run waits for.
type ChainPendingApprovalDTO struct {
	Gate              string    `json:"gate"`
	Seq               int       `json:"seq"`
	Round             int       `json:"round"`
	RequestedAt       time.Time `json:"requested_at"`
	WaitingSeconds    int64     `json:"waiting_seconds"`
	Stalled           bool      `json:"stalled"`
	ReworkAvailable   bool      `json:"rework_available"`
	ApproverAvailable bool      `json:"approver_available"`
	Verdict           string    `json:"verdict,omitempty"`
	Repo              string    `json:"repo,omitempty"`
	PR                int       `json:"pr,omitempty"`
	ReviewedCommit    string    `json:"reviewed_commit,omitempty"`
}

func (s *Server) pendingApprovalDTO(run *store.ChainRun, a *store.ChainPendingApproval) *ChainPendingApprovalDTO {
	if a == nil {
		return nil
	}
	out := &ChainPendingApprovalDTO{
		Gate: a.Gate, Seq: a.Seq, Round: a.Round, RequestedAt: a.RequestedAt,
		ReworkAvailable: a.ReworkAvailable(run.MaxRounds), ApproverAvailable: s.cfg.HasApprover(run.Owner),
		Verdict: a.Verdict, Repo: a.Repo, PR: a.PR, ReviewedCommit: a.ReviewedCommit,
	}
	waiting := max(s.nowFn().Sub(a.RequestedAt), 0)
	out.WaitingSeconds = int64(waiting / time.Second)
	out.Stalled = waiting > s.cfg.Chains.EffectiveStallAfter()
	return out
}

// ChainApprovalRequest is the body of POST /chains/{id}/approval.
type ChainApprovalRequest struct {
	Seq      int    `json:"seq"`
	Decision string `json:"decision"`
	Comment  string `json:"comment"`
}

// ChainApprovalResponse reports a recorded decision.
type ChainApprovalResponse struct {
	Run            *ChainRunDTO `json:"run"`
	Seq            int          `json:"seq"`
	Decision       string       `json:"decision"`
	AlreadyDecided bool         `json:"already_decided"`
}

// jsonEscapeRe walks escapes left to right: a surrogate pair, one surrogate, any other.
var jsonEscapeRe = regexp.MustCompile(`\\(?:u[dD][89abAB][0-9a-fA-F]{2}\\u[dD][c-fC-F][0-9a-fA-F]{2}|u[dD][89a-fA-F][0-9a-fA-F]{2}|.)`)

func hasLoneSurrogate(body []byte) bool {
	const loneLength = len(`\ud800`)
	for _, m := range jsonEscapeRe.FindAll(body, -1) {
		if len(m) == loneLength {
			return true
		}
	}
	return false
}

func (s *Server) handleDecideChainApproval(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, ok := authPrincipalFromContext(ctx)
	if !ok || p.tokenID == "" {
		writeError(w, http.StatusUnauthorized, "approval requires a named bearer token")
		return
	}
	if !p.hasScope(config.ScopeApprove) {
		writeJSON(w, http.StatusForbidden, ForbiddenResponse{Error: "forbidden: approval needs the approve scope", RequiredScope: config.ScopeApprove})
		return
	}
	var req ChainApprovalRequest
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	// The decoder would replace these with U+FFFD and record an unreadable comment.
	if !utf8.Valid(body) || hasLoneSurrogate(body) {
		writeError(w, http.StatusBadRequest, "invalid JSON body: the body must be valid UTF-8 without unpaired surrogates")
		return
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid JSON body: trailing data")
		return
	}
	if req.Seq <= 0 {
		writeError(w, http.StatusBadRequest, "seq is required")
		return
	}
	run, err := s.store.GetChainRun(ctx, r.PathValue("id"))
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeError(w, status, err.Error())
		return
	}
	if p.name == run.Owner {
		writeError(w, http.StatusForbidden, "forbidden: the token that registered the run cannot decide its approval")
		return
	}
	already, err := s.store.DecideChainApproval(ctx, run.ID, req.Seq, req.Decision, req.Comment, p.name)
	if err != nil {
		var ae *store.ChainApprovalError
		switch {
		case errors.As(err, &ae):
			writeJSON(w, http.StatusConflict, map[string]any{"error": ae.Message, "code": ae.Code})
		case errors.Is(err, store.ErrInvalidInput):
			writeError(w, http.StatusBadRequest, err.Error())
		default:
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	if run, err = s.store.GetChainRun(ctx, run.ID); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, ChainApprovalResponse{Run: toChainRunDTO(run), Seq: req.Seq, Decision: req.Decision, AlreadyDecided: already})
}
