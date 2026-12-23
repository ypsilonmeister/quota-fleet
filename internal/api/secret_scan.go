package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"

	"github.com/ypsilonmeister/quota-fleet/internal/admission"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/secretscan"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Secret scan of registrations and the allowance endpoints (docs/28).

const secretDetectedCode = "secret_detected"

// SecretRejection is the 400 body of a registration that holds a secret.
type SecretRejection struct {
	Error        string               `json:"error"`
	Code         string               `json:"code"`
	BlockedTotal int                  `json:"blocked_total"`
	Findings     []secretscan.Finding `json:"findings"`
}

// SecretRejectionMessage describes a blocked result without any matched text.
func SecretRejectionMessage(res secretscan.Result) string {
	if len(res.Blocked) == 0 {
		return "secret scan rejected the request"
	}
	f := res.Blocked[0]
	msg := fmt.Sprintf("secret scan rejected the request: %s at %s:%d:%d (fingerprint %s)", f.Rule, f.Name, f.Line, f.Column, f.Fingerprint)
	if res.BlockedTotal > 1 {
		msg += fmt.Sprintf(" and %d more", res.BlockedTotal-1)
	}
	return msg
}

type secretScanner struct {
	once    sync.Once
	scanner *secretscan.Scanner
	err     error
}

func (s *Server) secretScanMode() string { return s.cfg.EffectiveSecretScanMode() }

// scanner is Options.SecretScanner, or one built from the configuration on first use.
func (s *Server) scanner(ctx context.Context) (*secretscan.Scanner, error) {
	s.secrets.once.Do(func() {
		if s.secrets.scanner != nil {
			return
		}
		o, err := s.cfg.SecretScanOptions()
		if err != nil {
			s.secrets.err = err
			return
		}
		s.secrets.scanner, s.secrets.err = s.store.NewSecretScanner(context.WithoutCancel(ctx), o)
	})
	return s.secrets.scanner, s.secrets.err
}

// registrationScan is the scan of one registration request. It is computed as soon as the
// body is read and applied later, where the request would otherwise be accepted.
type registrationScan struct {
	http.ResponseWriter
	result secretscan.Result
	// blocked is set in enforce when something is not allowed.
	blocked bool
	// withhold keeps request input out of the log.
	withhold bool
	passed   bool
	replaced bool
}

// WriteHeader replaces a 400 written before the rejection point, so that no earlier error
// answers a request that holds a secret.
func (g *registrationScan) WriteHeader(status int) {
	if status == http.StatusBadRequest && g.blocked && !g.passed {
		g.replaced = true
		writeSecretRejection(g.ResponseWriter, g.result)
		return
	}
	g.ResponseWriter.WriteHeader(status)
}

func (g *registrationScan) Write(b []byte) (int, error) {
	if g.replaced {
		return len(b), nil
	}
	return g.ResponseWriter.Write(b)
}

func (g *registrationScan) Unwrap() http.ResponseWriter { return g.ResponseWriter }

// pass marks that the rejection point is behind: the request is answered from an existing
// row or holds nothing to reject.
func (g *registrationScan) pass() { g.passed = true }

// reject answers with the secret rejection.
func (g *registrationScan) reject() {
	g.passed = true
	writeSecretRejection(g.ResponseWriter, g.result)
}

// admission returns adm, silenced about request input when needed.
func (g *registrationScan) admission(adm *admission.Admission) *admission.Admission {
	if g.withhold {
		return adm.Withholding()
	}
	return adm
}

func writeSecretRejection(w http.ResponseWriter, res secretscan.Result) {
	writeJSON(w, http.StatusBadRequest, SecretRejection{
		Error: SecretRejectionMessage(res), Code: secretDetectedCode,
		BlockedTotal: res.BlockedTotal, Findings: res.Blocked,
	})
}

// scanRegistration scans every string of body, decoded as dst. ok is false after an error
// response: a scan that cannot run accepts nothing in enforce.
func (s *Server) scanRegistration(w http.ResponseWriter, r *http.Request, body []byte, dst any) (*registrationScan, bool) {
	g := &registrationScan{ResponseWriter: w}
	mode := s.secretScanMode()
	if mode == config.SecretScanOff {
		g.withhold = true
		return g, true
	}
	res, err := s.scanInputs(r.Context(), secretscan.JSONInputs(body, dst))
	if err != nil {
		if mode == config.SecretScanDryRun {
			s.logger.Printf("WARNING: secret scan (dry_run) could not run")
			g.withhold = true
			return g, true
		}
		writeError(w, http.StatusInternalServerError, "secret scan could not run")
		return nil, false
	}
	// An allowed match is still not to be printed.
	g.result, g.withhold = res, res.BlockedTotal > 0 || res.AllowedTotal > 0
	if res.BlockedTotal == 0 {
		return g, true
	}
	if mode == config.SecretScanEnforce {
		g.blocked = true
		return g, true
	}
	for _, f := range res.Blocked {
		s.logger.Printf("WARNING: secret scan (dry_run) on %s: rule=%s at %s:%d:%d fingerprint=%s", r.URL.Path, f.Rule, f.Name, f.Line, f.Column, f.Fingerprint)
	}
	return g, true
}

func (s *Server) scanInputs(ctx context.Context, inputs []secretscan.Input) (secretscan.Result, error) {
	sc, err := s.scanner(ctx)
	if err != nil {
		return secretscan.Result{}, err
	}
	allowed, err := s.store.SecretAllowed(ctx)
	if err != nil {
		return secretscan.Result{}, err
	}
	return sc.Scan(ctx, secretscan.PhaseRegister, allowed, inputs...)
}

// AllowSecretRequest is the body of POST /secret-allowances.
type AllowSecretRequest struct {
	Fingerprint string `json:"fingerprint"`
	Rule        string `json:"rule"`
	Reason      string `json:"reason"`
}

// ListSecretAllowancesResponse is returned by GET /secret-allowances.
type ListSecretAllowancesResponse struct {
	Allowances []store.SecretAllowance `json:"allowances"`
}

func (s *Server) handleAllowSecret(w http.ResponseWriter, r *http.Request) {
	var req AllowSecretRequest
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		writeError(w, http.StatusBadRequest, "could not read the request body")
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	scan, ok := s.scanRegistration(w, r, body, &req)
	if !ok {
		return
	}
	if err := decodeJSON(scan, r, &req, false); err != nil {
		writeError(scan, http.StatusBadRequest, err.Error())
		return
	}
	if scan.blocked {
		scan.reject()
		return
	}
	createdBy := ""
	if p, ok := authPrincipalFromContext(r.Context()); ok {
		createdBy = p.name
	}
	a, err := s.store.AllowSecret(r.Context(), store.SecretAllowance{
		Fingerprint: req.Fingerprint, Rule: req.Rule, Reason: req.Reason, CreatedBy: createdBy})
	switch {
	case errors.Is(err, store.ErrInvalidInput):
		writeError(w, http.StatusBadRequest, err.Error())
	case err != nil:
		writeError(w, http.StatusInternalServerError, "could not record the allowance")
	default:
		writeJSON(w, http.StatusCreated, a)
	}
}

func (s *Server) handleListSecretAllowances(w http.ResponseWriter, r *http.Request) {
	all, err := s.store.ListSecretAllowances(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read allowances")
		return
	}
	writeJSON(w, http.StatusOK, ListSecretAllowancesResponse{Allowances: all})
}

func (s *Server) handleRevokeSecretAllowance(w http.ResponseWriter, r *http.Request) {
	err := s.store.RevokeSecretAllowance(r.Context(), r.PathValue("fingerprint"))
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case err != nil:
		writeError(w, http.StatusInternalServerError, "could not revoke the allowance")
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}
