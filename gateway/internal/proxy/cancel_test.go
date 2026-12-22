package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/NickYuryev/budget-governor/gateway/internal/budget"
	"github.com/NickYuryev/budget-governor/gateway/internal/provider"
)

// leavingProvider's first call is abandoned by the client mid-flight (it
// cancels the request context, then fails); later calls answer normally.
type leavingProvider struct {
	calls  int
	cancel context.CancelFunc
}

func (p *leavingProvider) Name() string { return "openai" }
func (p *leavingProvider) Complete(ctx context.Context, req provider.Request) (provider.Response, error) {
	p.calls++
	if p.calls == 1 {
		p.cancel()
		return provider.Response{}, ctx.Err()
	}
	return provider.Response{Model: req.Model, Content: "ok", Usage: provider.Usage{TokensIn: 1, TokensOut: 1}}, nil
}
func (p *leavingProvider) Stream(ctx context.Context, req provider.Request, w provider.StreamWriter) error {
	return nil
}

func TestClientDisconnect_KeepsTheReservation(t *testing.T) {
	prov := &leavingProvider{}
	env := setupTestEnvWithOpenAI(t, "", prov)
	key := issueKey(t, env.sqlMock, "tenant-cancel", "agent")
	// Room for exactly one call's reservation. The provider bills an
	// abandoned call anyway, so hanging up must not free that room.
	env.configCache.Seed("tenant-cancel", "", "", budget.Limits{TokenLimit: 40})
	body := ClientChatRequest{Model: "gpt-4o-mini", Messages: []ClientMessage{{Role: "user", Content: "hi"}}, MaxTokens: 20}

	var buf bytes.Buffer
	json.NewEncoder(&buf).Encode(body)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	prov.cancel = cancel
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", &buf).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("X-Agent-Id", "agent-1")
	env.router.ServeHTTP(httptest.NewRecorder(), req)
	if prov.calls != 1 {
		t.Fatalf("first call never reached the provider (calls=%d)", prov.calls)
	}

	w := doRequest(env.router, http.MethodPost, "/v1/chat/completions", key, body, map[string]string{"X-Agent-Id": "agent-1"})
	if w.Code != http.StatusPaymentRequired {
		t.Fatalf("second call: status %d, body %s; hanging up refunded the call", w.Code, w.Body.String())
	}
}

func TestClientDisconnect_ChargesThePromptNotTheWholeReservation(t *testing.T) {
	prov := &leavingProvider{}
	env := setupTestEnvWithOpenAI(t, "", prov)
	key := issueKey(t, env.sqlMock, "tenant-cancel2", "agent")
	// The first call reserves ~2,500 tokens. Hanging up must cost its prompt
	// plus at most 1,024, leaving room for the 900-token second call.
	env.configCache.Seed("tenant-cancel2", "", "", budget.Limits{TokenLimit: 3000})
	big := ClientChatRequest{Model: "gpt-4o-mini", Messages: []ClientMessage{{Role: "user", Content: "hi"}}, MaxTokens: 2500}

	var buf bytes.Buffer
	json.NewEncoder(&buf).Encode(big)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	prov.cancel = cancel
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", &buf).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("X-Agent-Id", "agent-1")
	env.router.ServeHTTP(httptest.NewRecorder(), req)

	small := big
	small.MaxTokens = 900
	w := doRequest(env.router, http.MethodPost, "/v1/chat/completions", key, small, map[string]string{"X-Agent-Id": "agent-1"})
	if w.Code == http.StatusPaymentRequired {
		t.Fatalf("second call refused: the cancelled call kept its whole reservation: %s", w.Body.String())
	}
}
