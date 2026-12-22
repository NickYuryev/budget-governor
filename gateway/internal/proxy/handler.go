package proxy

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/NickYuryev/budget-governor/gateway/internal/auth"
	"github.com/NickYuryev/budget-governor/gateway/internal/budget"
	"github.com/NickYuryev/budget-governor/gateway/internal/observability"
	"github.com/NickYuryev/budget-governor/gateway/internal/policy"
	"github.com/NickYuryev/budget-governor/gateway/internal/provider"
)

// defaultOutputTokenEstimate is used for pre-flight dollar-budget
// estimation when the client didn't specify max_tokens. It intentionally
// over-reserves somewhat (see internal/provider.EstimateTokens docs) --
// the bucket is reconciled to actual usage immediately after the call.
const defaultOutputTokenEstimate = 4096

// Handler wires authentication, budget enforcement, provider dispatch,
// the cost advisor, the policy engine, and observability into the
// gateway's single client-facing endpoint. Every field is a narrow
// interface/struct so the handler is unit-testable without a real
// Postgres/Redis (see handler_test.go).
type Handler struct {
	AuthStore    *auth.Store
	ConfigCache  *budget.ConfigCache
	Enforcer     *budget.Enforcer
	Router       ProviderRouter
	Advisor      *AdvisorClient
	PolicyConfig policy.Config
	Metrics      *observability.Metrics
	Logger       *observability.AsyncLogger
	SpendWriter  *SpendWriter
	DB           *sql.DB // used only off the hot path, for recent-call history on budget pressure
	Now          func() time.Time
	Logf         *slog.Logger
}

func (h *Handler) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

// RegisterRoutes attaches the gateway's HTTP surface to r.
func (h *Handler) RegisterRoutes(r gin.IRouter) {
	r.POST("/v1/chat/completions", h.authMiddleware(auth.ScopeAgent, auth.ScopeAdmin), h.ChatCompletions)
	r.GET("/v1/models", h.authMiddleware(auth.ScopeAgent, auth.ScopeAdmin), h.ListModels)
	r.GET("/v1/opencode.json", h.authMiddleware(auth.ScopeAgent, auth.ScopeAdmin), h.OpencodeConfig)
	r.GET("/v1/budgets", h.authMiddleware(auth.ScopeAdmin), h.ListBudgets)
	r.GET("/v1/me", h.authMiddleware(auth.ScopeAgent, auth.ScopeAdmin), h.Me)
}

// authMiddleware validates the Authorization header and enforces that
// the resolved identity carries at least one of the allowed scopes.
func (h *Handler) authMiddleware(allowed ...auth.Scope) gin.HandlerFunc {
	return func(c *gin.Context) {
		header := c.GetHeader("Authorization")
		if !strings.HasPrefix(header, "Bearer ") {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": gin.H{"message": "Budget Governor: no key was sent. Run the setup command from your invite, then open a new terminal.", "reason": "unauthenticated"}})
			return
		}
		rawKey := strings.TrimPrefix(header, "Bearer ")
		if rawKey == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": gin.H{"message": "Budget Governor: no key was sent. Run the setup command from your invite, then open a new terminal.", "reason": "unauthenticated"}})
			return
		}

		identity, err := h.AuthStore.Authenticate(c.Request.Context(), rawKey)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": gin.H{"message": "Budget Governor: this key does not work. It may have been replaced or removed. Ask your team admin for a new invite.", "reason": "unauthenticated"}})
			return
		}

		ok := false
		for _, s := range allowed {
			if identity.HasScope(s) {
				ok = true
				break
			}
		}
		if !ok {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": gin.H{"message": "api key lacks required scope", "reason": "insufficient_scope"}})
			return
		}

		c.Set("identity", identity)
		c.Next()
	}
}

func identityFrom(c *gin.Context) auth.Identity {
	v, _ := c.Get("identity")
	id, _ := v.(auth.Identity)
	return id
}

// ChatCompletions is the gateway's core hot-path handler. See
// docs/ARCHITECTURE.md for the full sequence diagram this implements.
func (h *Handler) ChatCompletions(c *gin.Context) {
	start := h.now()
	traceID := uuid.NewString()
	identity := identityFrom(c)

	body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, maxRequestBytes))
	if err != nil {
		c.JSON(http.StatusBadRequest, ErrorResponse{}.withMessage("could not read request body: "+err.Error(), "invalid_request"))
		return
	}
	req, toolsText, err := parseChatRequest(body)
	if err != nil {
		c.JSON(http.StatusBadRequest, ErrorResponse{}.withMessage("invalid request body: "+err.Error(), "invalid_request"))
		return
	}
	// An unpriced model would spend uncapped, and one whose upstream isn't
	// configured fails with that upstream's confusing auth error: refuse both.
	if !h.Router.Available(req.Model) {
		msg := fmt.Sprintf("Budget Governor: model %q is not available here.", req.Model)
		if s := h.Router.closestModel(req.Model); s != "" {
			msg += fmt.Sprintf(" Did you mean %q?", s)
		}
		c.JSON(http.StatusNotFound, ErrorResponse{}.withMessage(msg+" GET /v1/models lists the models you can use.", "model_not_found"))
		return
	}

	agentID := c.GetHeader("X-Agent-Id")
	taskID := c.GetHeader("X-Task-Id")
	// A key issued to one agent always spends as that agent: the header is
	// optional and may not name someone else, so a member can neither skip
	// their own cap nor spend from a teammate's.
	if identity.AgentID != "" {
		if agentID != "" && agentID != identity.AgentID {
			c.JSON(http.StatusForbidden, ErrorResponse{}.withMessage("this api key belongs to agent "+identity.AgentID+"; X-Agent-Id must match or be omitted", "agent_mismatch"))
			return
		}
		agentID = identity.AgentID
	}

	req.TenantID = identity.TenantID
	req.AgentID = agentID
	req.TaskID = taskID
	req.TraceID = traceID

	refs := h.ConfigCache.Resolve(identity.TenantID, agentID, taskID)
	if len(refs) == 0 {
		// Fail closed: a tenant with no budget configured at all cannot
		// spend, by design (see docs/ARCHITECTURE.md's failure-modes
		// table). This is different from a *configured* budget of 0,
		// which would enforce/reject normally via the Lua script.
		h.finish(c, req, nil, budget.Decision{}, "rejected", "no_budget_configured", start, provider.Usage{}, 0, http.StatusForbidden)
		c.JSON(http.StatusForbidden, ErrorResponse{}.withMessage("no budget configured for this tenant/agent/task", "no_budget_configured"))
		return
	}

	estTokensIn := provider.EstimateMessagesTokens(req.System, req.Messages) + provider.EstimateTokens(toolsText)
	estTokensOut := outputEstimate(req)
	estTokens := int64(estTokensIn + estTokensOut)
	estUSD := provider.CostUSD(req.Model, estTokensIn, 0, estTokensOut)

	decision, err := h.Enforcer.CheckAndDecrement(c.Request.Context(), refs, estTokens, estUSD)
	if err != nil {
		h.Logf.Error("budget backend unavailable", "trace_id", traceID, "error", err)
		c.JSON(http.StatusServiceUnavailable, ErrorResponse{}.withMessage("budget backend unavailable", "budget_backend_unavailable"))
		return
	}

	if decision.Allowed {
		h.dispatch(c, req, refs, estTokens, estUSD, "allowed", "", start)
		return
	}

	// Budget pressure: consult the advisor (bounded, async to the hot
	// path by construction -- this branch is not it), then let the
	// deterministic policy engine decide. See docs/DECISIONS.md ADR-003.
	h.handleBudgetPressure(c, req, refs, decision, estTokensIn, estTokens, estUSD, start)
}

// outputEstimate is the reply size reserved up front for a call.
// What a call cancelled before its reply started is charged for, on top of
// its prompt.
const cancelledOutputTokens = 1024

func outputEstimate(req provider.Request) int {
	if req.MaxTokens > 0 {
		return req.MaxTokens
	}
	return defaultOutputTokenEstimate
}

// nothingCanFit reports whether the bucket that failed is too empty for any
// retry the policy could approve: even the cheapest allowed model still has
// to read the input and write a minimal reply. When it is, the advisor is
// skipped: an exhausted tenant under fan-out would otherwise send every
// request through the slow advisor path just to be rejected.
func nothingCanFit(refs []budget.BucketRef, d budget.Decision, model string, estTokensIn int, minReply int64) bool {
	minTokens := float64(int64(estTokensIn) + minReply)
	minUSD := provider.CostUSD(model, estTokensIn, 0, int(minReply))
	for _, alt := range provider.CheaperAlternatives(model) {
		if c := provider.CostUSD(alt, estTokensIn, 0, int(minReply)); c < minUSD {
			minUSD = c
		}
	}
	for _, r := range refs {
		if r.Scope != d.FailedScope {
			continue
		}
		if r.Limits.TokenLimit > 0 && d.RemainingTokens < minTokens {
			return true
		}
		if r.Limits.DollarLimit > 0 && d.RemainingUSD < minUSD {
			return true
		}
	}
	return false
}

func (h *Handler) handleBudgetPressure(c *gin.Context, req provider.Request, refs []budget.BucketRef, decision budget.Decision, estTokensIn int, estTokens int64, estUSD float64, start time.Time) {
	if nothingCanFit(refs, decision, req.Model, estTokensIn, h.PolicyConfig.MinPartialAllowanceTokens) {
		h.Metrics.AdvisorInvocations.WithLabelValues(req.TenantID, "skipped_exhausted").Inc()
		h.reject(c, req, refs, decision, policy.Outcome{}, estUSD, start)
		return
	}
	advisorCtx, cancel := context.WithTimeout(c.Request.Context(), 300*time.Millisecond)
	defer cancel()

	recentCalls := h.recentCalls(advisorCtx, req.TenantID, req.AgentID)

	suggestions, err := h.Advisor.Advise(advisorCtx, adviseRequest{
		TenantID:        req.TenantID,
		AgentID:         req.AgentID,
		TaskID:          req.TaskID,
		RequestedModel:  req.Model,
		EstimatedTokens: estTokens,
		RemainingTokens: decision.RemainingTokens,
		RemainingUSD:    decision.RemainingUSD,
		FailedScope:     string(decision.FailedScope),
		RecentCalls:     recentCalls,
	})
	outcome := "error"
	if err != nil {
		h.Logf.Warn("advisor call failed, falling back to deterministic reject", "trace_id", req.TraceID, "error", err)
		suggestions = nil
	} else if len(suggestions) > 0 {
		outcome = "suggested"
	} else {
		outcome = "no_suggestions"
	}
	h.Metrics.AdvisorInvocations.WithLabelValues(req.TenantID, outcome).Inc()

	policyOutcome := policy.Decide(policy.Context{
		RequestedModel:  req.Model,
		RequestedTokens: estTokens,
		RemainingTokens: decision.RemainingTokens,
		RemainingUSD:    decision.RemainingUSD,
		FailedScope:     decision.FailedScope,
		FailReason:      decision.Reason,
		HasTools:        hasTools(req),
	}, suggestions, h.PolicyConfig)

	switch policyOutcome.Action {
	case policy.ActionRetryWithModel:
		retryReq := req
		retryReq.Model = policyOutcome.Model
		retryTokensOut := outputEstimate(retryReq)
		retryTokens := int64(estTokensIn + retryTokensOut)
		retryUSD := provider.CostUSD(retryReq.Model, estTokensIn, 0, retryTokensOut)

		retryDecision, err := h.Enforcer.CheckAndDecrement(c.Request.Context(), refs, retryTokens, retryUSD)
		if err == nil && retryDecision.Allowed {
			// decision_reason keeps the model the caller asked for, so spend
			// views can show what the reroute saved.
			notice := rerouteNotice(req.Model, retryReq.Model, decision.RemainingUSD)
			h.dispatchAdvised(c, retryReq, refs, retryTokens, retryUSD, "rerouted_from:"+req.Model, policyOutcome.Advice, notice, start)
			return
		}
		h.reject(c, req, refs, decision, policyOutcome, estUSD, start)

	case policy.ActionPartialAllowance:
		retryReq := req
		retryReq.MaxTokens = int(policyOutcome.MaxTokens)
		retryTokens := int64(estTokensIn) + policyOutcome.MaxTokens
		retryUSD := provider.CostUSD(retryReq.Model, estTokensIn, 0, int(policyOutcome.MaxTokens))

		retryDecision, err := h.Enforcer.CheckAndDecrement(c.Request.Context(), refs, retryTokens, retryUSD)
		if err == nil && retryDecision.Allowed {
			notice := shortenedNotice(policyOutcome.MaxTokens, decision.RemainingUSD)
			h.dispatchAdvised(c, retryReq, refs, retryTokens, retryUSD, "capped_max_tokens", policyOutcome.Advice, notice, start)
			return
		}
		h.reject(c, req, refs, decision, policyOutcome, estUSD, start)

	default:
		h.reject(c, req, refs, decision, policyOutcome, estUSD, start)
	}
}

// reject refuses a call that doesn't fit the budget. It answers 402, like
// OpenRouter does when credits run out: clients retry a 429 (opencode did
// for 75 s), but waiting doesn't bring a spent budget back.
func (h *Handler) reject(c *gin.Context, req provider.Request, refs []budget.BucketRef, decision budget.Decision, outcome policy.Outcome, needUSD float64, start time.Time) {
	reason := outcome.Reason
	if reason == "" {
		reason = decision.Reason
	}
	h.finish(c, req, nil, decision, "rejected", string(reason), start, provider.Usage{}, 0, http.StatusPaymentRequired)

	resp := ErrorResponse{}.withMessage(blockedMessage(refs, decision, needUSD, time.Now()), string(reason))
	resp.Error.RemainingTokens = decision.RemainingTokens
	resp.Error.RemainingUSD = decision.RemainingUSD
	resp.Error.Advice = outcome.Advice
	c.JSON(http.StatusPaymentRequired, resp)
}

// recentCalls fetches the last 20 spend_events for this agent to give the
// advisor real usage history. Best-effort: a query failure returns an
// empty slice rather than failing the request -- the advisor still
// functions (with less context) if this lookup fails.
func (h *Handler) recentCalls(ctx context.Context, tenantID, agentID string) []CallRecord {
	if h.DB == nil || agentID == "" {
		return nil
	}
	rows, err := h.DB.QueryContext(ctx, `
		SELECT model, tokens_in, tokens_out, cost_usd
		FROM spend_events
		WHERE tenant_id = $1 AND agent_id = $2
		ORDER BY created_at DESC
		LIMIT 20
	`, tenantID, agentID)
	if err != nil {
		h.Logf.Warn("recent call history query failed", "error", err)
		return nil
	}
	defer rows.Close()

	var out []CallRecord
	for rows.Next() {
		var r CallRecord
		if err := rows.Scan(&r.Model, &r.TokensIn, &r.TokensOut, &r.CostUSD); err != nil {
			continue
		}
		out = append(out, r)
	}
	return out
}

// dispatch performs the actual upstream call for an allowed request.
func (h *Handler) dispatch(c *gin.Context, req provider.Request, refs []budget.BucketRef, estTokens int64, estUSD float64, decisionLabel, reason string, start time.Time) {
	h.doDispatch(c, req, refs, estTokens, estUSD, decisionLabel, reason, "", "", start)
}

func (h *Handler) dispatchAdvised(c *gin.Context, req provider.Request, refs []budget.BucketRef, estTokens int64, estUSD float64, reason, advice, notice string, start time.Time) {
	h.doDispatch(c, req, refs, estTokens, estUSD, "advised_retry", reason, advice, notice, start)
}

// notice, when set, is prepended to the reply text (see notice.go).
func (h *Handler) doDispatch(c *gin.Context, req provider.Request, refs []budget.BucketRef, estTokens int64, estUSD float64, decisionLabel, reason, advice, notice string, start time.Time) {
	p := h.Router.Select(req.Model)

	if req.Stream {
		h.streamDispatch(c, req, refs, estTokens, estUSD, decisionLabel, reason, advice, notice, start, p)
		return
	}

	resp, err := p.Complete(c.Request.Context(), req)
	if err != nil {
		h.handleProviderError(c, req, refs, estTokens, estUSD, start, err)
		return
	}

	// Reconcile the pre-flight estimate against actual usage -- refund
	// (or, rarely, further debit) the bucket, see budget.Enforcer.Reconcile.
	actualUSD := resp.CostUSD
	if err := h.Enforcer.Reconcile(context.WithoutCancel(c.Request.Context()), refs, estTokens, estUSD, int64(resp.Usage.TokensIn+resp.Usage.TokensOut), actualUSD); err != nil {
		h.Logf.Warn("bucket reconcile failed", "trace_id", req.TraceID, "error", err)
	}

	h.finish(c, req, refs, budget.Decision{Allowed: true}, decisionLabel, reason, start, resp.Usage, actualUSD, http.StatusOK)

	if resp.Raw != nil {
		raw := resp.Raw
		if notice != "" {
			raw = injectNotice(raw, notice)
		}
		writeRawCompletion(c, raw, actualUSD, advice)
		return
	}

	out := ClientChatResponse{
		ID:      resp.ID,
		Object:  "chat.completion",
		Model:   resp.Model,
		CostUSD: actualUSD,
		Choices: []ClientChatChoice{{
			Index:        0,
			Message:      ClientMessage{Role: "assistant", Content: notice + resp.Content},
			FinishReason: resp.FinishReason,
		}},
		Usage: ClientChatUsage{
			PromptTokens:     resp.Usage.TokensIn,
			CompletionTokens: resp.Usage.TokensOut,
			TotalTokens:      resp.Usage.TokensIn + resp.Usage.TokensOut,
		},
	}
	if advice != "" {
		out.BudgetAdvisory = advice
		c.Header("X-Budget-Advisory", advice)
	}
	c.JSON(http.StatusOK, out)
}

func (h *Handler) handleProviderError(c *gin.Context, req provider.Request, refs []budget.BucketRef, estTokens int64, estUSD float64, start time.Time, err error) {
	if c.Request.Context().Err() != nil {
		// The caller hung up before the reply started. The provider bills the
		// prompt and whatever it generated before it saw the cancel, so keep
		// that much; keeping the whole reservation charged an agent's cancelled
		// side call (opencode reserves 30k+ output tokens) ~100x its real cost.
		// shortcut: 1024 output tokens is a guess at "generated before the
		// cancel"; use OpenRouter's /generation cost if this proves too low.
		in := int(estTokens) - outputEstimate(req)
		usage := provider.Usage{TokensIn: in, TokensOut: min(outputEstimate(req), cancelledOutputTokens)}
		cost := provider.CostUSD(req.Model, usage.TokensIn, 0, usage.TokensOut)
		if rerr := h.Enforcer.Reconcile(context.WithoutCancel(c.Request.Context()), refs, estTokens, estUSD, int64(usage.TokensIn+usage.TokensOut), cost); rerr != nil {
			h.Logf.Warn("bucket reconcile on cancel failed", "trace_id", req.TraceID, "error", rerr)
		}
		h.finish(c, req, refs, budget.Decision{Allowed: true}, "allowed", "client_cancelled", start, usage, cost, 499)
		return
	}
	// The call never reached (or never completed enough to bill against)
	// the provider successfully: refund the full reservation.
	if rerr := h.Enforcer.Reconcile(context.WithoutCancel(c.Request.Context()), refs, estTokens, estUSD, 0, 0); rerr != nil {
		h.Logf.Warn("bucket refund-on-error failed", "trace_id", req.TraceID, "error", rerr)
	}

	var perr *provider.ProviderError
	status := http.StatusBadGateway
	if errors.As(err, &perr) {
		status = mapProviderStatus(perr.StatusCode)
		h.Metrics.ProviderErrorsTotal.WithLabelValues(providerNameFor(h.Router, req.Model), statusClass(status)).Inc()
	}

	h.finish(c, req, refs, budget.Decision{}, "rejected", "upstream_error", start, provider.Usage{}, 0, status)
	c.JSON(status, ErrorResponse{}.withMessage(providerMessage(err), "upstream_error"))
}

// providerMessage is the upstream error text without its type prefix. A 401 or
// 402 is about the gateway's own key, which the caller would take for theirs.
func providerMessage(err error) string {
	var perr *provider.ProviderError
	if errors.As(err, &perr) {
		switch perr.StatusCode {
		case http.StatusUnauthorized:
			return "Budget Governor: the model provider rejected the team's key (" + perr.Message + "). Your own key is fine. Tell your team admin."
		case http.StatusPaymentRequired:
			return "Budget Governor: the team's account with the model provider is out of credit (" + perr.Message + "). Tell your team admin."
		}
		return perr.Message
	}
	return err.Error()
}

func mapProviderStatus(providerStatus int) int {
	switch {
	case providerStatus == 0:
		return http.StatusBadGateway
	case providerStatus == 429:
		return http.StatusTooManyRequests
	case providerStatus >= 500:
		return http.StatusBadGateway
	default:
		return providerStatus
	}
}

func statusClass(status int) string {
	if status >= 500 {
		return "5xx"
	}
	return "4xx"
}

func providerNameFor(r ProviderRouter, model string) string {
	return r.Select(model).Name()
}

// finish emits the structured log line, Prometheus metrics, and async
// spend-event write common to every terminal outcome (allowed, advised,
// rejected). This is the single place those three observability
// obligations are discharged, so no code path can accidentally skip one.
func (h *Handler) finish(c *gin.Context, req provider.Request, refs []budget.BucketRef, decision budget.Decision, decisionLabel, reason string, start time.Time, usage provider.Usage, costUSD float64, statusCode int) {
	latency := h.now().Sub(start)

	h.Metrics.RequestsTotal.WithLabelValues(req.TenantID, req.Model, decisionLabel).Inc()
	h.Metrics.RequestDuration.WithLabelValues(req.TenantID, req.Model, decisionLabel).Observe(latency.Seconds())
	if usage.TokensIn > 0 {
		h.Metrics.TokensTotal.WithLabelValues(req.TenantID, req.Model, "in").Add(float64(usage.TokensIn))
	}
	if usage.TokensOut > 0 {
		h.Metrics.TokensTotal.WithLabelValues(req.TenantID, req.Model, "out").Add(float64(usage.TokensOut))
	}
	if costUSD > 0 {
		h.Metrics.CostUSDTotal.WithLabelValues(req.TenantID, req.AgentID, req.Model).Add(costUSD)
	}
	if decisionLabel == "rejected" {
		h.Metrics.RejectionsTotal.WithLabelValues(req.TenantID, reason).Inc()
	}
	for _, r := range refs {
		if r.Limits.TokenLimit > 0 {
			saturation := 1 - (decision.RemainingTokens / float64(r.Limits.TokenLimit))
			h.Metrics.BucketSaturation.WithLabelValues(req.TenantID, string(r.Scope)).Set(saturation)
		}
	}

	h.Logger.Log(observability.RequestLog{
		TraceID:        req.TraceID,
		TenantID:       req.TenantID,
		AgentID:        req.AgentID,
		TaskID:         req.TaskID,
		Model:          req.Model,
		Provider:       providerNameFor(h.Router, req.Model),
		TokensIn:       usage.TokensIn,
		TokensOut:      usage.TokensOut,
		CostUSD:        costUSD,
		Decision:       decisionLabel,
		DecisionReason: reason,
		LatencyMs:      latency.Milliseconds(),
		StatusCode:     statusCode,
	})

	if h.SpendWriter != nil {
		h.SpendWriter.Enqueue(SpendEvent{
			TenantID:       req.TenantID,
			AgentID:        req.AgentID,
			TaskID:         req.TaskID,
			Model:          req.Model,
			TokensIn:       usage.TokensIn,
			TokensOut:      usage.TokensOut,
			CostUSD:        costUSD,
			TraceID:        req.TraceID,
			Decision:       decisionLabel,
			DecisionReason: reason,
		})
	}
}

func (e ErrorResponse) withMessage(message, reason string) ErrorResponse {
	e.Error.Message = message
	e.Error.Reason = reason
	return e
}

// maxRequestBytes caps one request body. Agent requests carry whole files
// and long histories, so this is generous.
const maxRequestBytes = 32 << 20

// writeRawCompletion returns an upstream chat.completion body unchanged
// (tool_calls included) plus the gateway's additive budget fields.
func writeRawCompletion(c *gin.Context, raw json.RawMessage, costUSD float64, advice string) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		c.JSON(http.StatusBadGateway, ErrorResponse{}.withMessage("provider returned invalid JSON", "upstream_error"))
		return
	}
	obj["cost_usd"], _ = json.Marshal(costUSD)
	if advice != "" {
		obj["budget_advisory"], _ = json.Marshal(advice)
		c.Header("X-Budget-Advisory", advice)
	}
	c.JSON(http.StatusOK, obj)
}

// ListModels answers GET /v1/models in OpenAI's format with the models
// this gateway can actually serve (priced, upstream configured).
func (h *Handler) ListModels(c *gin.Context) {
	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
	}
	data := []model{}
	for _, m := range h.Router.Models() {
		data = append(data, model{ID: m, Object: "model", OwnedBy: provider.Family(m)})
	}
	c.JSON(http.StatusOK, gin.H{"object": "list", "data": data})
}

// OpencodeConfig answers GET /v1/opencode.json with an opencode config for
// this gateway, at the address the caller reached it on. The key stays in
// the BG_API_KEY environment variable.
func (h *Handler) OpencodeConfig(c *gin.Context) {
	scheme := "http"
	if c.Request.TLS != nil || c.GetHeader("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	models := gin.H{}
	for _, m := range h.Router.Models() {
		if provider.Family(m) != "mock" {
			models[m] = gin.H{"name": m}
		}
	}
	c.IndentedJSON(http.StatusOK, gin.H{
		"$schema": "https://opencode.ai/config.json",
		"provider": gin.H{"budget-governor": gin.H{
			"npm":     "@ai-sdk/openai-compatible",
			"name":    "Budget Governor",
			"options": gin.H{"baseURL": scheme + "://" + c.Request.Host + "/v1", "apiKey": "{env:BG_API_KEY}"},
			"models":  models,
		}},
	})
}

// ListBudgets answers GET /v1/budgets with the caps and spend this gateway
// is enforcing right now for the caller's team, straight from the buckets.
// Spend includes what calls in flight have reserved.
func (h *Handler) ListBudgets(c *gin.Context) {
	type item struct {
		AgentID       string  `json:"agent_id"` // "" for the team-wide cap
		LimitUSD      float64 `json:"limit_usd"`
		SpentUSD      float64 `json:"spent_usd"`
		WindowSeconds int64   `json:"window_seconds"` // 0: never resets
	}
	out := []item{}
	for agentID, ref := range h.ConfigCache.TenantRefs(identityFrom(c).TenantID) {
		if ref.Limits.DollarLimit <= 0 {
			continue
		}
		left, err := h.leftUSD(c.Request.Context(), ref)
		if err != nil {
			c.JSON(http.StatusServiceUnavailable, ErrorResponse{}.withMessage("budget backend unavailable", "budget_backend_unavailable"))
			return
		}
		out = append(out, item{AgentID: agentID, LimitUSD: ref.Limits.DollarLimit, SpentUSD: ref.Limits.DollarLimit - left, WindowSeconds: ref.Limits.WindowSeconds})
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}

// leftUSD reads what a bucket has left. A zero-cost check reads it with the
// enforcement script itself, so window resets and refills apply the same way.
func (h *Handler) leftUSD(ctx context.Context, ref budget.BucketRef) (float64, error) {
	d, err := h.Enforcer.CheckAndDecrement(ctx, []budget.BucketRef{ref}, 0, 0)
	return d.RemainingUSD, err
}

// meBudget is one dollar cap as GET /v1/me reports it.
type meBudget struct {
	CapUSD        float64 `json:"cap_usd"`
	SpentUSD      float64 `json:"spent_usd"`
	LeftUSD       float64 `json:"left_usd"`
	Period        string  `json:"period"`         // "total", "daily" or "<n>s"
	WindowSeconds int64   `json:"window_seconds"` // 0: never resets
}

// Me answers GET /v1/me with the caller's own cap and the team's, from the
// same live buckets GET /v1/budgets reads, so members can see what is left.
// ?format=text returns one human-readable line.
func (h *Handler) Me(c *gin.Context) {
	id := identityFrom(c)
	refs := h.ConfigCache.TenantRefs(id.TenantID)
	read := func(ref budget.BucketRef, ok bool) (*meBudget, error) {
		if !ok || ref.Limits.DollarLimit <= 0 {
			return nil, nil
		}
		left, err := h.leftUSD(c.Request.Context(), ref)
		if err != nil {
			return nil, err
		}
		left = max(0, left)
		l := ref.Limits
		period := "total"
		if l.WindowSeconds == 86400 {
			period = "daily"
		} else if l.WindowSeconds > 0 {
			period = fmt.Sprintf("%ds", l.WindowSeconds)
		}
		return &meBudget{CapUSD: l.DollarLimit, SpentUSD: l.DollarLimit - left, LeftUSD: left, Period: period, WindowSeconds: l.WindowSeconds}, nil
	}
	var mine, team *meBudget
	var err error
	if id.AgentID != "" {
		ref, ok := refs[id.AgentID]
		mine, err = read(ref, ok)
	}
	if err == nil {
		ref, ok := refs[""]
		team, err = read(ref, ok)
	}
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, ErrorResponse{}.withMessage("budget backend unavailable", "budget_backend_unavailable"))
		return
	}
	name := h.agentName(c.Request.Context(), id.AgentID)

	if c.Query("format") == "text" {
		var b strings.Builder
		if name != "" {
			b.WriteString(name + ": ")
		}
		if mine != nil {
			fmt.Fprintf(&b, "You have %s of %s left (%s).", usd(mine.LeftUSD), usd(mine.CapUSD), mine.Period)
		} else {
			b.WriteString("No personal cap.")
		}
		if team != nil && team.CapUSD < 0.000001 { // $0 (see configcache): the admin closed it
			b.WriteString(" Team: the budget is closed.")
		} else if team != nil {
			fmt.Fprintf(&b, " Team: %s of %s left (%s).", usd(team.LeftUSD), usd(team.CapUSD), team.Period)
		}
		c.String(http.StatusOK, b.String()+"\n")
		return
	}
	resp := gin.H{"agent_id": id.AgentID, "name": name, "team": team}
	if mine != nil {
		resp["cap_usd"], resp["spent_usd"], resp["left_usd"], resp["period"], resp["window_seconds"] = mine.CapUSD, mine.SpentUSD, mine.LeftUSD, mine.Period, mine.WindowSeconds
	}
	c.JSON(http.StatusOK, resp)
}

// agentName looks up a member's name; best-effort, "" when unknown.
func (h *Handler) agentName(ctx context.Context, agentID string) string {
	if h.DB == nil || agentID == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var name string
	_ = h.DB.QueryRowContext(ctx, `SELECT name FROM agents WHERE id = $1`, agentID).Scan(&name)
	return name
}
