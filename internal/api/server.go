package api

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/admission"
	"github.com/ypsilonmeister/quota-fleet/internal/agentver"
	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/jsonsafe"
	"github.com/ypsilonmeister/quota-fleet/internal/push"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/rough"
	"github.com/ypsilonmeister/quota-fleet/internal/secretscan"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
	"github.com/ypsilonmeister/quota-fleet/internal/ui"
)

const (
	defaultMaxClaimed = 3
	maxBodyBytes      = 1 << 20 // 1 MiB
)

// GateReleaseResult represents the outcome of an immediate re-evaluation release attempt for a held job.
type GateReleaseResult struct {
	Released     bool
	JobID        int64
	SelectedPool string
	Reason       string
}

// GateReleaser decouples the HTTP API server from the concrete Quota Gate checker implementation.
type GateReleaser interface {
	ReleaseHeld(ctx context.Context, heldID string) (*GateReleaseResult, error)
}

// AgentChecker decouples the HTTP API server from the concrete agent version prober.
type AgentChecker interface {
	CheckOnce(ctx context.Context) (*agentver.CheckResult, error)
}

// Options configures the HTTP API Server.
type Options struct {
	InstanceID  string
	MaxClaimed  int
	Token       string
	Tokens      []config.APITokenConfig
	RequireAuth bool
	Logger      *log.Logger

	// Quota Gate integration settings (off | dry-run | enforce).
	GateMode string
	// SelectorMode is off | record | apply (docs/19). Empty means off.
	SelectorMode     string
	EvaluatorMode    string
	QuotaUsageFile   string
	QuotaUsageFormat string
	Pace             config.PaceConfig
	QuotaStaleAfter  time.Duration
	Pools            map[string]config.PoolConfig
	// Non-sensitive configured names exposed by GET /meta.
	Hosts  []string
	Agents []string
	// Config provides host/agent pin and manual_update policies for GET /agents.
	Config *config.Config
	// MCPHandler, when non-nil, is mounted at /mcp behind bearer authentication (docs/13).
	// Unlike the JSON API, /mcp never allows anonymous access: with no tokens configured it
	// answers 401 even when RequireAuth is false.
	// It receives the authenticated API handler so tool calls re-enter the normal API path
	// (scope enforcement and created_by recording) with the caller's own token.
	MCPHandler func(backend http.Handler) http.Handler
	// JobEvents registers GET /events, the job status SSE stream (docs/14).
	JobEvents bool
	// WebPushPublicKey, when non-empty, registers the /push endpoints and is the VAPID
	// public key they hand out (docs/16). The private key is never given to the server.
	WebPushPublicKey string
	// EventsHeartbeat overrides the SSE heartbeat interval in tests when positive.
	EventsHeartbeat time.Duration
	// GateReleaser handles POST /gate/held/{id}/release via immediate quota re-evaluation.
	GateReleaser GateReleaser
	// Worktrees runs managed worktree cleanup requests (docs/28). Optional.
	Worktrees WorktreeOperator
	// ExplainAutoRelease reports whether the periodic release loop is active.
	ExplainAutoRelease func() string
	// AgentChecker handles POST /agents/check via immediate host×agent version probing.
	AgentChecker AgentChecker
	// HostAccess runs commands on configured hosts. When set, POST /jobs with an effort asks the
	// job's host whether its agent CLI takes the effort option (docs/21 §3). Without it (mock
	// adapter, tests) only the configuration is checked.
	HostAccess adapter.HostFileAccessProvider
	// EffortProbeTimeout bounds that host probe; zero means defaultEffortProbeTimeout.
	EffortProbeTimeout time.Duration
	// ReviewGateEnabled turns on POST /decision/review-verdict (docs/18). When false the
	// endpoint answers 503.
	ReviewGateEnabled bool
	// ReviewJudge makes the judgments for that endpoint. Without a judge that has an API
	// key the endpoint answers 503.
	ReviewJudge ReviewJudge
	// Now overrides the evaluation clock in tests when non-nil.
	Now func() time.Time
	// SnapshotLoader optionally overrides loading usage snapshots from QuotaUsageFile in tests.
	SnapshotLoader func() (*quota.Snapshot, error)
	// ReviewOutcomesEnabled reports chains.outcomes.enabled in GET /review-outcomes
	// (docs/29). Stored results are served either way.
	ReviewOutcomesEnabled bool
	// Chains configures the chain run endpoints (docs/22).
	Chains ChainOptions
	// PRReader reads pull requests (read only) for POST /chains/{id}/resume. Without it a
	// resume that needs the PR answers 503.
	PRReader chain.PRReader
	// PublishGrants resolves publish_repo against the publish GitHub App installation.
	// Without it v2 registration and resume are refused.
	PublishGrants chain.PublishGrantResolver
	// WorkdirAccess gives file access to a chain workspace for POST /chains/{id}/resume.
	WorkdirAccess     adapter.WorkdirFileAccessProvider
	JobLogReader      adapter.JobLogReader
	JobLogReadTimeout time.Duration
	// SecretScanner scans registrations (docs/28). Nil builds one from Config.
	SecretScanner *secretscan.Scanner
	// RoughResults serves captured per-run outputs, diffs, and non-git changed files (Issue #240).
	RoughResults *rough.ResultsStore
	// RoughWake wakes RoughDriver after API mutations (Start, Prompt, Pause).
	RoughWake func()
}

// ChainOptions configures the chain run endpoints and their GET /status section.
type ChainOptions struct {
	// MaxRoundsCap rejects max_rounds above it (chains.max_rounds_cap, default 10).
	MaxRoundsCap int
	// DriverStaleAfter marks the Chain Driver stale in GET /status when its last sweep is
	// older (3 × chains.sweep_interval). Zero disables the flag.
	DriverStaleAfter time.Duration
}

type apiToken struct {
	name     string
	token    string
	scopes   []string
	scopeSet map[string]struct{}
}

type authContextKey struct{}

type authPrincipal struct {
	name string
	// tokenID is push.TokenID of the presented token, empty for anonymous access.
	tokenID  string
	scopes   []string
	scopeSet map[string]struct{}
}

func (p authPrincipal) hasScope(scope string) bool {
	_, ok := p.scopeSet[scope]
	return ok
}

func authPrincipalFromContext(ctx context.Context) (authPrincipal, bool) {
	p, ok := ctx.Value(authContextKey{}).(authPrincipal)
	return p, ok
}

func normalizeScopes(scopes []string) ([]string, map[string]struct{}) {
	rawSet := make(map[string]struct{}, len(scopes))
	for _, sc := range scopes {
		if config.ValidAPIScope(sc) {
			rawSet[sc] = struct{}{}
		}
	}
	out := make([]string, 0, len(rawSet))
	for _, sc := range config.AllAPIScopes {
		if _, ok := rawSet[sc]; ok {
			out = append(out, sc)
		}
	}
	return out, rawSet
}

// Server exposes the quota-fleet Job Store over an HTTP JSON API.
type Server struct {
	// Review verdict gate (docs/18).
	reviewGateEnabled bool
	reviewJudge       ReviewJudge

	store            *store.Store
	instanceID       string
	maxClaimed       int
	tokens           []apiToken
	requireAuth      bool
	logger           *log.Logger
	gateMode         string
	pace             config.PaceConfig
	selectorMode     string
	evaluatorMode    string
	quotaUsageFile   string
	quotaUsageFormat string
	quotaStaleAfter  time.Duration
	pools            map[string]config.PoolConfig
	hosts            []string
	agents           []string
	cfg              *config.Config
	gateReleaser     GateReleaser
	worktrees        WorktreeOperator
	agentChecker     AgentChecker
	effortProbe      *effortProber
	nowFn            func() time.Time
	snapshotLoader   func() (*quota.Snapshot, error)
	eventsHeartbeat  time.Duration
	webPushPublicKey string
	handler          http.Handler
	adm              *admission.Admission
	chains           ChainOptions
	prReader         chain.PRReader
	publishGrants    chain.PublishGrantResolver
	workdirAccess    adapter.WorkdirFileAccessProvider
	jobLogs          jobLogReads
	secrets          secretScanner
	roughResults     *rough.ResultsStore
	roughWake        func()

	reviewOutcomesEnabled bool

	explainAutoRelease     func() string
	planAfterFirstReadHook func() // test-only hook invoked after planTx pins its first read
}

// NewServer constructs an HTTP API server backed by st.
func NewServer(st *store.Store, opts Options) *Server {
	maxClaimed := opts.MaxClaimed
	if maxClaimed <= 0 {
		maxClaimed = defaultMaxClaimed
	}
	logger := opts.Logger
	if logger == nil {
		logger = log.Default()
	}
	selectorMode := strings.TrimSpace(opts.SelectorMode)
	if selectorMode == "" {
		selectorMode = config.SelectorModeOff
	}
	gateMode := strings.TrimSpace(opts.GateMode)
	if gateMode == "" {
		gateMode = config.GateModeOff
	}
	evaluatorMode := strings.TrimSpace(opts.EvaluatorMode)
	if evaluatorMode == "" {
		evaluatorMode = config.DefaultEvaluatorMode
	}
	staleAfter := opts.QuotaStaleAfter
	if staleAfter <= 0 {
		staleAfter = config.DefaultQuotaStaleAfter
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	hostNames := append([]string(nil), opts.Hosts...)
	agentNames := append([]string(nil), opts.Agents...)
	if opts.Config != nil {
		for h := range opts.Config.Hosts {
			hostNames = append(hostNames, h)
		}
		agentNames = append(agentNames, opts.Config.AllAgents()...)
	}

	tokens := make([]apiToken, 0, len(opts.Tokens)+1)
	if opts.Token != "" {
		allScopes, allScopeSet := normalizeScopes(config.DefaultAPIScopes)
		tokens = append(tokens, apiToken{
			name:     config.LegacyTokenName,
			token:    opts.Token,
			scopes:   allScopes,
			scopeSet: allScopeSet,
		})
	}
	for _, t := range opts.Tokens {
		if t.Token == "" {
			continue
		}
		sc, scSet := normalizeScopes(t.Scopes)
		tokens = append(tokens, apiToken{
			name:     strings.TrimSpace(t.Name),
			token:    t.Token,
			scopes:   sc,
			scopeSet: scSet,
		})
	}

	eventsHeartbeat := opts.EventsHeartbeat
	if eventsHeartbeat <= 0 {
		eventsHeartbeat = defaultEventsHeartbeat
	}

	usageFormat := strings.TrimSpace(opts.QuotaUsageFormat)
	if usageFormat == "" {
		usageFormat = config.UsageFormatLegacy
	}

	s := &Server{
		reviewGateEnabled: opts.ReviewGateEnabled,
		reviewJudge:       opts.ReviewJudge,

		reviewOutcomesEnabled: opts.ReviewOutcomesEnabled,

		store:            st,
		instanceID:       opts.InstanceID,
		maxClaimed:       maxClaimed,
		tokens:           tokens,
		requireAuth:      opts.RequireAuth,
		logger:           logger,
		gateMode:         gateMode,
		pace:             opts.Pace,
		selectorMode:     selectorMode,
		evaluatorMode:    evaluatorMode,
		quotaUsageFile:   strings.TrimSpace(opts.QuotaUsageFile),
		quotaUsageFormat: usageFormat,
		quotaStaleAfter:  staleAfter,
		pools:            opts.Pools,
		hosts:            normalizeSortedNames(hostNames),
		agents:           normalizeSortedNames(agentNames),
		cfg:              opts.Config,
		gateReleaser:     opts.GateReleaser,
		worktrees:        opts.Worktrees,
		agentChecker:     opts.AgentChecker,
		effortProbe:      newEffortProber(opts.HostAccess, opts.EffortProbeTimeout, nowFn),
		nowFn:            nowFn,
		snapshotLoader:   opts.SnapshotLoader,
		eventsHeartbeat:  eventsHeartbeat,
		webPushPublicKey: opts.WebPushPublicKey,
		chains:           opts.Chains,
		prReader:         opts.PRReader,
		publishGrants:    opts.PublishGrants,
		workdirAccess:    opts.WorkdirAccess,
		jobLogs:          jobLogReads{reader: opts.JobLogReader, timeout: opts.JobLogReadTimeout},

		explainAutoRelease: opts.ExplainAutoRelease,
		secrets:            secretScanner{scanner: opts.SecretScanner},
		roughResults:       opts.RoughResults,
		roughWake:          opts.RoughWake,
	}
	s.adm = admission.New(admission.Options{
		CheckModelLaunch: func(job *store.Job) error { return adapter.CheckModelLaunch(opts.Config, job) },

		Store:        s.store,
		GateMode:     gateMode,
		SelectorMode: selectorMode,
		Pace:         opts.Pace,
		Pools:        opts.Pools,
		StaleAfter:   staleAfter,
		UsageFile:    strings.TrimSpace(opts.QuotaUsageFile),
		UsageFormat:  usageFormat,
		Now:          nowFn,
		LoadSnapshot: opts.SnapshotLoader,
		GetJob:       st.GetJob,
		Logger:       logger,
	})

	if len(s.tokens) == 0 && !s.requireAuth {
		s.logger.Printf("WARNING: api.token and api.tokens are empty; HTTP API is running without authentication (intended for localhost only)")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /jobs", s.requireScope(config.ScopeRegister, s.handleCreateJob))
	mux.HandleFunc("GET /jobs", s.requireScope(config.ScopeRead, s.handleListJobs))
	mux.HandleFunc("GET /jobs/{id}/log", s.requireScope(config.ScopeRead, s.handleGetJobLog))
	mux.HandleFunc("GET /jobs/{id}", s.requireScope(config.ScopeRead, s.handleGetJob))
	mux.HandleFunc("POST /jobs/{id}/claim", s.requireScope(config.ScopeWorker, s.handleClaimJob))
	mux.HandleFunc("POST /jobs/{id}/complete", s.requireScope(config.ScopeWorker, s.handleCompleteJob))
	mux.HandleFunc("POST /jobs/{id}/fail", s.requireScope(config.ScopeWorker, s.handleFailJob))
	mux.HandleFunc("PATCH /jobs/{id}/agent", s.requireScope(config.ScopeOperate, s.handleReassignQueuedJob))
	mux.HandleFunc("POST /jobs/{id}/cancel", s.requireScope(config.ScopeOperate, s.handleCancelJob))
	mux.HandleFunc("POST /jobs/{id}/cancel-claimed", s.requireScope(config.ScopeWorker, s.handleCancelClaimedJob))
	mux.HandleFunc("POST /jobs/{id}/requeue", s.requireScope(config.ScopeOperate, s.handleRequeueJob))
	mux.HandleFunc("POST /jobs/{id}/reset", s.requireScope(config.ScopeOperate, s.handleResetJob))
	mux.HandleFunc("POST /jobs/{id}/release-workspace", s.requireScope(config.ScopeOperate, s.handleReleaseWorkspace))
	mux.HandleFunc("POST /jobs/{id}/reject-invalid", s.requireScope(config.ScopeWorker, s.handleRejectInvalidJob))
	mux.HandleFunc("POST /jobs/{id}/deliver", s.requireScope(config.ScopeOperate, s.handleDeliverJob))
	mux.HandleFunc("GET /worktrees", s.requireScope(config.ScopeRead, s.handleListWorktrees))
	mux.HandleFunc("GET /worktrees/{id}", s.requireScope(config.ScopeRead, s.handleGetWorktree))
	mux.HandleFunc("POST /worktrees/{id}/cleanup", s.requireScope(config.ScopeOperate, s.handleCleanupWorktree))
	mux.HandleFunc("POST /worktrees/{id}/forget", s.requireScope(config.ScopeOperate, s.handleForgetWorktree))
	mux.HandleFunc("POST /chains", s.requireScope(config.ScopeRegister, s.handleCreateChain))
	mux.HandleFunc("GET /chains", s.requireScope(config.ScopeRead, s.handleListChains))
	mux.HandleFunc("GET /chains/{id}", s.requireScope(config.ScopeRead, s.handleGetChain))
	mux.HandleFunc("GET /integration", s.requireScope(config.ScopeRead, s.handleIntegration))
	mux.HandleFunc("POST /integration/entries/{id}/move", s.requireScope(config.ScopeOperate, s.handleIntegrationChange("move")))
	mux.HandleFunc("POST /integration/entries/{id}/park", s.requireScope(config.ScopeOperate, s.handleIntegrationChange("park")))
	mux.HandleFunc("POST /integration/entries/{id}/retry", s.requireScope(config.ScopeOperate, s.handleIntegrationChange("retry")))
	mux.HandleFunc("POST /integration/entries/{id}/withdraw", s.requireScope(config.ScopeOperate, s.handleIntegrationChange("withdraw")))
	mux.HandleFunc("GET /path-overlaps", s.requireScope(config.ScopeRead, s.handlePathOverlaps))
	mux.HandleFunc("GET /review-outcomes", s.requireScope(config.ScopeRead, s.handleReviewOutcomes))
	// operate, or the token that registered the run (checked in the handler, docs/22 §9).
	mux.HandleFunc("POST /chains/{id}/cancel", s.handleCancelChain)
	// operate, or the token that registered the run, plus register+publish (Issue #104).
	mux.HandleFunc("POST /chains/{id}/resume", s.handleResumeChain)
	mux.HandleFunc("GET /usage/stats", s.requireScope(config.ScopeRead, s.handleUsageStats))
	mux.HandleFunc("GET /projects", s.requireScope(config.ScopeRead, s.handleProjects))
	// approve scope and not the owner (checked in the handler, docs/29).
	mux.HandleFunc("POST /chains/{id}/approval", s.handleDecideChainApproval)
	mux.HandleFunc("GET /status", s.requireScope(config.ScopeRead, s.handleStatus))
	mux.HandleFunc("GET /meta", s.requireScope(config.ScopeRead, s.handleMeta))
	mux.HandleFunc("GET /meta/readonly", s.requireScope(config.ScopeRead, s.handleMetaReadOnly))
	mux.HandleFunc("GET /deliveries", s.requireScope(config.ScopeRead, s.handleDeliveries))
	mux.HandleFunc("GET /host-gate", s.requireScope(config.ScopeRead, s.handleHostGate))
	mux.HandleFunc("PUT /host-gate/{host}/pause", s.requireScope(config.ScopeOperate, s.handlePauseHost))
	mux.HandleFunc("DELETE /host-gate/{host}/pause", s.requireScope(config.ScopeOperate, s.handlePauseHost))
	mux.HandleFunc("POST /jobs/{id}/resume-preparation", s.requireScope(config.ScopeOperate, s.handleResumePreparation))
	mux.HandleFunc("POST /jobs/{id}/resolve-stopped-claim", s.requireScope(config.ScopeOperate, s.handleResolveStoppedClaim))
	mux.HandleFunc("DELETE /gate/cooldowns/{pool}", s.requireScope(config.ScopeOperate, s.handleClearCooldown))
	mux.HandleFunc("GET /gate/held", s.requireScope(config.ScopeRead, s.handleListHeldJobs))
	mux.HandleFunc("PATCH /gate/held/{id}/agent", s.requireScope(config.ScopeOperate, s.handleReassignHeldJob))
	mux.HandleFunc("POST /gate/held/{id}/release", s.requireScope(config.ScopeOperate, s.handleReleaseHeldJob))
	mux.HandleFunc("DELETE /gate/held/{id}", s.requireScope(config.ScopeOperate, s.handleCancelHeldJob))
	mux.HandleFunc("GET /schedule/decisions/summary", s.requireScope(config.ScopeRead, s.handleScheduleSummary))
	mux.HandleFunc("GET /schedule/decisions", s.requireScope(config.ScopeRead, s.handleListScheduleDecisions))
	mux.HandleFunc("GET /gate/decisions/pace", s.requireScope(config.ScopeRead, s.handleGatePaceSummary))
	mux.HandleFunc("GET /gate/decisions", s.requireScope(config.ScopeRead, s.handleListGateDecisions))
	mux.HandleFunc("GET /plan/dry-run", s.requireScope(config.ScopeRead, s.handlePlanDryRun))
	mux.HandleFunc("POST /plan/dry-run", s.requireScope(config.ScopeRead, s.handlePlanDryRun))
	mux.HandleFunc("GET /usage/consumption", s.requireScope(config.ScopeRead, s.handleUsageConsumption))
	mux.HandleFunc("GET /agents", s.requireScope(config.ScopeRead, s.handleGetAgents))
	mux.HandleFunc("GET /agents/events", s.requireScope(config.ScopeRead, s.handleListAgentEvents))
	mux.HandleFunc("POST /agents/check", s.requireScope(config.ScopeOperate, s.handleCheckAgents))
	// docs/18: a verdict can drive a merge, so like /events this route has no anonymous
	// fallback even when require_auth is false.
	mux.Handle("POST /decision/review-verdict",
		s.requireTokenAuth(s.requireScope(config.ScopeOperate, s.handleReviewVerdict)))
	mux.HandleFunc("POST /secret-allowances", s.requireScope(config.ScopeOperate, s.handleAllowSecret))
	mux.HandleFunc("GET /secret-allowances", s.requireScope(config.ScopeOperate, s.handleListSecretAllowances))
	mux.HandleFunc("DELETE /secret-allowances/{fingerprint}", s.requireScope(config.ScopeOperate, s.handleRevokeSecretAllowance))
	mux.HandleFunc("POST /rough-tasks", s.requireScope(config.ScopeRegister, s.handleCreateRoughTask))
	mux.HandleFunc("GET /rough-tasks", s.requireScope(config.ScopeRead, s.handleListRoughTasks))
	mux.HandleFunc("GET /rough-tasks/{id}", s.requireScope(config.ScopeRead, s.handleGetRoughTask))
	mux.HandleFunc("DELETE /rough-tasks/{id}", s.requireScope(config.ScopeOperate, s.handleDeleteRoughTask))
	mux.HandleFunc("POST /rough-tasks/{id}/start", s.requireScope(config.ScopeOperate, s.handleStartRoughTask))
	mux.HandleFunc("POST /rough-tasks/{id}/pause", s.requireScope(config.ScopeOperate, s.handlePauseRoughTask))
	mux.HandleFunc("POST /rough-tasks/{id}/prompt", s.requireScope(config.ScopeOperate, s.handlePromptRoughTask))
	mux.HandleFunc("PATCH /rough-tasks/{id}/settings", s.requireScope(config.ScopeOperate, s.handleUpdateRoughTaskSettings))
	mux.HandleFunc("POST /rough-tasks/{id}/items", s.requireScope(config.ScopeOperate, s.handleAddRoughTaskItem))
	mux.HandleFunc("PATCH /rough-tasks/{id}/items/{item_id}", s.requireScope(config.ScopeOperate, s.handleUpdateRoughTaskItem))
	mux.HandleFunc("DELETE /rough-tasks/{id}/items/{item_id}", s.requireScope(config.ScopeOperate, s.handleDeleteRoughTaskItem))
	mux.HandleFunc("POST /rough-tasks/{id}/items/reorder", s.requireScope(config.ScopeOperate, s.handleReorderRoughTaskItems))
	mux.HandleFunc("GET /rough-tasks/{id}/runs", s.requireScope(config.ScopeRead, s.handleListRoughTaskRuns))
	mux.HandleFunc("GET /rough-tasks/{id}/runs/{seq}", s.requireScope(config.ScopeRead, s.handleGetRoughTaskRun))
	mux.HandleFunc("GET /rough-tasks/{id}/runs/{seq}/files", s.requireScope(config.ScopeRead, s.handleGetRoughTaskRunFile))
	mux.HandleFunc("GET /rough-tasks/{id}/runs/{seq}/files/{path...}", s.requireScope(config.ScopeRead, s.handleGetRoughTaskRunFile))
	apiHandler := s.authMiddleware(mux)
	uiHandler := ui.NewHandler()

	rootMux := http.NewServeMux()
	// UI shell and static assets contain no job or config data and are served without auth.
	rootMux.Handle("/ui", uiHandler)
	rootMux.Handle("/ui/", uiHandler)
	// All JSON API endpoints remain protected by authMiddleware.
	if opts.MCPHandler != nil {
		mcpHandler := s.requireTokenAuth(opts.MCPHandler(s.explainRoutes(apiHandler)))
		rootMux.Handle("/mcp", mcpHandler)
		rootMux.Handle("/mcp/", mcpHandler)
	}
	if opts.JobEvents {
		// docs/14: /events always needs a bearer token. Unlike the JSON API it has no
		// anonymous fallback.
		rootMux.Handle("GET /events", s.requireTokenAuth(s.requireScope(config.ScopeRead, s.handleJobEvents)))
	}
	if s.webPushPublicKey != "" {
		// docs/16: like /events, no anonymous access. A subscriber receives job results.
		handle := func(pattern, scope string, handler http.HandlerFunc) {
			rootMux.Handle(pattern, s.requireTokenAuth(s.requireScope(scope, handler)))
		}
		handle("GET /push/vapid-public-key", config.ScopeRead, s.handleVAPIDPublicKey)
		// Registering also needs read: the token must be able to see what is pushed.
		handle("POST /push/subscriptions", config.ScopeOperate,
			s.requireScope(config.ScopeRead, s.handleCreatePushSubscription))
		handle("DELETE /push/subscriptions", config.ScopeOperate, s.handleDeletePushSubscription)
	}
	rootMux.Handle("/", apiHandler)

	s.handler = s.explainRoutes(rootMux)
	return s
}

// Handler returns the http.Handler for the API server (including auth middleware).
func (s *Server) Handler() http.Handler {
	return s.handler
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	allScopes, allScopeSet := normalizeScopes(config.DefaultAPIScopes)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(s.tokens) == 0 {
			if s.requireAuth {
				writeError(w, http.StatusUnauthorized, "unauthorized: server api token is not configured")
				return
			}
			ctx := context.WithValue(r.Context(), authContextKey{}, authPrincipal{
				name:     "",
				scopes:   allScopes,
				scopeSet: allScopeSet,
			})
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}

		authHeader := r.Header.Get("Authorization")
		scheme, presented, ok := strings.Cut(authHeader, " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") {
			writeError(w, http.StatusUnauthorized, "unauthorized: missing or invalid bearer token")
			return
		}

		presentedBytes := []byte(presented)
		var matched *apiToken
		for i := range s.tokens {
			if subtle.ConstantTimeCompare(presentedBytes, []byte(s.tokens[i].token)) == 1 && matched == nil {
				matched = &s.tokens[i]
			}
		}
		if matched == nil {
			writeError(w, http.StatusUnauthorized, "unauthorized: invalid bearer token")
			return
		}

		ctx := context.WithValue(r.Context(), authContextKey{}, authPrincipal{
			name:     matched.name,
			tokenID:  push.TokenID(matched.token),
			scopes:   matched.scopes,
			scopeSet: matched.scopeSet,
		})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// requireTokenAuth is authMiddleware without the anonymous fallback: when no tokens are
// configured every request is rejected.
func (s *Server) requireTokenAuth(next http.Handler) http.Handler {
	if len(s.tokens) > 0 {
		return s.authMiddleware(next)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusUnauthorized, "unauthorized: server api token is not configured")
	})
}

func (s *Server) requireScope(scope string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, ok := authPrincipalFromContext(r.Context())
		if !ok || !p.hasScope(scope) {
			writeJSON(w, http.StatusForbidden, ForbiddenResponse{
				Error:         fmt.Sprintf("forbidden: missing required scope %q", scope),
				RequiredScope: scope,
			})
			return
		}
		next(w, r)
	}
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	counts, err := s.store.CountByStatus(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	out := make(map[string]int64, len(store.AllStatuses))
	var total int64
	for _, st := range store.AllStatuses {
		n := counts[st]
		out[string(st)] = n
		total += n
	}

	instanceID := s.instanceID
	if instanceID == "" {
		if id, err := s.store.GetMeta(r.Context(), "instance_id"); err == nil {
			instanceID = id
		}
	}

	var cooldowns []CooldownSummaryDTO
	if s.store.CooldownsEnabled() {
		opts, err := s.cooldownEvaluation(r.Context(), s.loadSnapshotForMeta())
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		for _, c := range opts.Cooldowns {
			if c.Active(opts.Now) {
				item := cooldownSummary(c, opts.Now)
				item.Pool = c.Pool
				cooldowns = append(cooldowns, item)
			}
		}
		sort.Slice(cooldowns, func(i, j int) bool { return cooldowns[i].Pool < cooldowns[j].Pool })
	}
	requeued, err := s.store.CountRateLimitRequeued(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	scheduling, err := s.store.SchedulingStatus(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, StatusResponse{
		Cooldowns:         cooldowns,
		InstanceID:        instanceID,
		Counts:            out,
		Total:             total,
		Chains:            s.chainStatus(r.Context()),
		RateLimitRequeued: requeued,
		Scheduling:        scheduling,
	})
}

func (s *Server) loadSnapshotForMeta() *quota.Snapshot {
	snap, err := s.loadUsageSnapshot()
	if err != nil {
		return nil
	}
	return snap
}

func (s *Server) loadUsageSnapshot() (*quota.Snapshot, error) {
	if s.snapshotLoader != nil {
		return s.snapshotLoader()
	}
	if s.quotaUsageFile == "" {
		return nil, nil
	}
	return quota.LoadUsageFileWithFormat(s.quotaUsageFile, s.quotaUsageFormat)
}

func normalizeSortedNames(names []string) []string {
	if len(names) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(names))
	out := make([]string, 0, len(names))
	for _, n := range names {
		trimmed := strings.TrimSpace(n)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	sort.Strings(out)
	return out
}

func (s *Server) handleDeliveries(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	status := store.DeliveryStatusUndelivered
	if v := strings.TrimSpace(q.Get("status")); v != "" {
		st := store.DeliveryStatus(v)
		if !st.Valid() {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid delivery status %q", v))
			return
		}
		status = st
	}

	var limit int
	if v := strings.TrimSpace(q.Get("limit")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid limit %q", v))
			return
		}
		limit = n
	}

	page, err := s.store.ListDeliveriesPage(r.Context(), store.ListDeliveriesFilter{
		Status: status,
		Cursor: strings.TrimSpace(q.Get("cursor")),
		Limit:  limit,
	})
	if err != nil {
		if errors.Is(err, store.ErrInvalidInput) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, DeliveriesResponse{
		Jobs:       toJobDTOs(page.Jobs),
		NextCursor: page.NextCursor,
		HasMore:    page.HasMore,
	})
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any, allowEmpty bool) error {
	if r.Body == nil {
		if allowEmpty {
			return nil
		}
		return errors.New("request body is required")
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	if err := json.NewDecoder(bytes.NewReader(body)).Decode(dst); err != nil {
		if errors.Is(err, io.EOF) && allowEmpty {
			return nil
		}
		return errors.New("invalid JSON body: " + jsonsafe.Describe(err, body, dst))
	}
	return nil
}

// decodeOptionalJSONObject accepts an empty body, leaving dst unchanged, or a body that
// is exactly one JSON object. Unlike decodeJSON it rejects null and trailing data.
func decodeOptionalJSONObject(w http.ResponseWriter, r *http.Request, dst any) error {
	if r.Body == nil {
		return nil
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	if len(body) == 0 {
		return nil
	}
	if !bytes.HasPrefix(bytes.TrimLeft(body, " \t\r\n"), []byte("{")) {
		return errors.New("invalid JSON body: want a JSON object")
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return errors.New("invalid JSON body: " + jsonsafe.Describe(err, body, dst))
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, ErrorResponse{Error: message})
}
