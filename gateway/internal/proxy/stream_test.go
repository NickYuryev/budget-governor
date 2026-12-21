package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/NickYuryev/budget-governor/gateway/internal/budget"
	"github.com/NickYuryev/budget-governor/gateway/internal/provider"
)

// brokenStream sends three chunks, then fails without a usage chunk.
type brokenStream struct{ provider.Provider }

func (brokenStream) Name() string { return "openai" }
func (brokenStream) Stream(_ context.Context, _ provider.Request, w provider.StreamWriter) error {
	for range 3 {
		if err := w.Write(provider.StreamChunk{DeltaContent: "hi "}); err != nil {
			return err
		}
	}
	return errors.New("connection reset")
}

type budgetItem struct {
	AgentID       string  `json:"agent_id"`
	LimitUSD      float64 `json:"limit_usd"`
	SpentUSD      float64 `json:"spent_usd"`
	WindowSeconds int64   `json:"window_seconds"`
}

func listBudgets(t *testing.T, env *testEnv, key string) map[string]budgetItem {
	t.Helper()
	w := doRequest(env.router, http.MethodGet, "/v1/budgets", key, nil, nil)
	var resp struct{ Data []budgetItem }
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &resp) != nil {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	out := map[string]budgetItem{}
	for _, b := range resp.Data {
		out[b.AgentID] = b
	}
	return out
}

func TestStream_InterruptedCallIsBilledNotRefunded(t *testing.T) {
	env := setupTestEnvWithOpenAI(t, "http://127.0.0.1:1", brokenStream{})
	env.configCache.Seed("tenant-cut", "", "", budget.Limits{DollarLimit: 10})
	key := issueKey(t, env.sqlMock, "tenant-cut", "admin")
	w := doRequest(env.router, http.MethodPost, "/v1/chat/completions", key, ClientChatRequest{
		Model: "gpt-4o", Stream: true, MaxTokens: 4000,
		Messages: []ClientMessage{{Role: "user", Content: strings.Repeat("word ", 4000)}},
	}, nil)
	if !strings.Contains(w.Body.String(), `"error"`) || strings.Contains(w.Body.String(), "[DONE]") {
		t.Errorf("client must see the break, got tail %q", w.Body.String()[max(0, w.Body.Len()-200):])
	}
	spent := listBudgets(t, env, key)[""].SpentUSD
	prompt := provider.CostUSD("gpt-4o", 4000, 0, 0)
	reserved := provider.CostUSD("gpt-4o", 4000, 0, 4000)
	if spent < prompt*0.8 || spent > reserved*0.5 {
		t.Errorf("spent = %v, want about the prompt's %v, not 0 and not the reserved %v", spent, prompt, reserved)
	}
}

func TestListBudgets(t *testing.T) {
	env := setupTestEnv(t, "http://127.0.0.1:1")
	env.configCache.Seed("tenant-b", "", "", budget.Limits{DollarLimit: 50})
	env.configCache.Seed("tenant-b", "ann", "", budget.Limits{DollarLimit: 5, WindowSeconds: 86400})
	env.configCache.Seed("tenant-other", "", "", budget.Limits{DollarLimit: 99})
	key := issueKey(t, env.sqlMock, "tenant-b", "admin")
	w := doRequest(env.router, http.MethodPost, "/v1/chat/completions", key, ClientChatRequest{
		Model: "gpt-4o", MaxTokens: 100, Messages: []ClientMessage{{Role: "user", Content: "hi"}},
	}, map[string]string{"X-Agent-Id": "ann"})
	if w.Code != http.StatusOK {
		t.Fatalf("call: %d %s", w.Code, w.Body.String())
	}
	var call struct {
		CostUSD float64 `json:"cost_usd"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &call)

	got := listBudgets(t, env, key)
	if len(got) != 2 {
		t.Fatalf("want only this tenant's two budgets, got %+v", got)
	}
	for id, want := range map[string]budgetItem{"": {LimitUSD: 50}, "ann": {LimitUSD: 5, WindowSeconds: 86400}} {
		b := got[id]
		if b.LimitUSD != want.LimitUSD || b.WindowSeconds != want.WindowSeconds || call.CostUSD <= 0 || math.Abs(b.SpentUSD-call.CostUSD) > 1e-9 {
			t.Errorf("%q = %+v, want limit %v, spend %v", id, b, want.LimitUSD, call.CostUSD)
		}
	}

	member := issueAgentKey(t, env.sqlMock, "tenant-m", "agent", "ann")
	if w := doRequest(env.router, http.MethodGet, "/v1/budgets", member, nil, nil); w.Code != http.StatusForbidden {
		t.Errorf("member key: status = %d, want 403", w.Code)
	}
}

func TestStream_RecordsWhyItStopped(t *testing.T) {
	for want, cancelClient := range map[string]bool{"client_cancelled": true, "stream_interrupted": false} {
		env := setupTestEnvWithOpenAI(t, "http://127.0.0.1:1", brokenStream{})
		env.configCache.Seed("tenant-why", "", "", budget.Limits{DollarLimit: 10})
		key := issueKey(t, env.sqlMock, "tenant-why", "admin")
		ctx, cancel := context.WithCancel(context.Background())
		body := `{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		w := &hangUp{ResponseRecorder: httptest.NewRecorder()}
		if cancelClient {
			w.onWrite = cancel
		}
		env.router.ServeHTTP(w, req)
		cancel()
		flushed, stop := context.WithCancel(context.Background())
		stop()
		env.asyncLogger.Run(flushed)
		if !strings.Contains(env.logBuf.String(), want) {
			t.Errorf("log = %s, want %s", env.logBuf.String(), want)
		}
	}
}

// hangUp runs onWrite as the first bytes reach the client.
type hangUp struct {
	*httptest.ResponseRecorder
	onWrite func()
}

func (h *hangUp) Write(b []byte) (int, error) {
	if h.onWrite != nil {
		h.onWrite()
	}
	return h.ResponseRecorder.Write(b)
}

func TestMe_ShowsOwnAndTeamLeft(t *testing.T) {
	env := setupTestEnv(t, "http://127.0.0.1:1")
	env.configCache.Seed("tenant-me", "", "", budget.Limits{DollarLimit: 50})
	env.configCache.Seed("tenant-me", "ann", "", budget.Limits{DollarLimit: 5, WindowSeconds: 86400})
	key := issueAgentKey(t, env.sqlMock, "tenant-me", "agent", "ann")
	w := doRequest(env.router, http.MethodPost, "/v1/chat/completions", key, ClientChatRequest{
		Model: "gpt-4o", MaxTokens: 100, Messages: []ClientMessage{{Role: "user", Content: "hi"}},
	}, nil)
	var call struct {
		CostUSD float64 `json:"cost_usd"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &call) != nil || call.CostUSD <= 0 {
		t.Fatalf("call: %d %s", w.Code, w.Body.String())
	}

	w = doRequest(env.router, http.MethodGet, "/v1/me", key, nil, nil)
	var me struct {
		Cap    float64 `json:"cap_usd"`
		Spent  float64 `json:"spent_usd"`
		Left   float64 `json:"left_usd"`
		Period string  `json:"period"`
		Team   struct {
			Left float64 `json:"left_usd"`
		} `json:"team"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &me) != nil {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	if me.Cap != 5 || me.Period != "daily" || math.Abs(me.Spent-call.CostUSD) > 1e-9 || math.Abs(me.Left-(5-call.CostUSD)) > 1e-9 || math.Abs(me.Team.Left-(50-call.CostUSD)) > 1e-9 {
		t.Errorf("me = %s, want cap 5 daily, spent %v", w.Body.String(), call.CostUSD)
	}

	w = doRequest(env.router, http.MethodGet, "/v1/me?format=text", key, nil, nil)
	want := fmt.Sprintf("You have $%.2f of $5.00 left (daily). Team: $%.2f of $50.00 left (total).\n", 5-call.CostUSD, 50-call.CostUSD)
	if w.Code != http.StatusOK || w.Body.String() != want {
		t.Errorf("text = %q, want %q", w.Body.String(), want)
	}
	if w := doRequest(env.router, http.MethodGet, "/v1/me", "", nil, nil); w.Code != http.StatusUnauthorized {
		t.Errorf("without a key: status = %d, want 401", w.Code)
	}
}
