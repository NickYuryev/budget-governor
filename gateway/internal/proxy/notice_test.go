package proxy

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/NickYuryev/budget-governor/gateway/internal/budget"
	"github.com/NickYuryev/budget-governor/gateway/internal/provider"
)

func TestInjectNotice(t *testing.T) {
	got := injectNotice(json.RawMessage(`{"id":"x","choices":[{"message":{"role":"assistant","content":"hi","tool_calls":[{"id":"t"}]}}]}`), "N: ")
	var obj struct {
		ID      string `json:"id"`
		Choices []struct {
			Message struct {
				Content   string            `json:"content"`
				ToolCalls []json.RawMessage `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(got, &obj); err != nil {
		t.Fatal(err)
	}
	if obj.ID != "x" || obj.Choices[0].Message.Content != "N: hi" || len(obj.Choices[0].Message.ToolCalls) != 1 {
		t.Errorf("notice must prepend and keep everything else: %s", got)
	}
	// A tool-call-only reply has null content: the notice becomes the text.
	if got := injectNotice(json.RawMessage(`{"choices":[{"message":{"content":null}}]}`), "N"); !strings.Contains(string(got), `"content":"N"`) {
		t.Errorf("null content: %s", got)
	}
	// Shapes it doesn't understand pass through untouched.
	for _, raw := range []string{`{"choices":[]}`, `not json`, `{"choices":[{"message":{"content":[{"type":"text"}]}}]}`} {
		if got := injectNotice(json.RawMessage(raw), "N"); string(got) != raw {
			t.Errorf("%s changed to %s", raw, got)
		}
	}
}

func TestBlockedMessage(t *testing.T) {
	now := time.Date(2026, 12, 11, 15, 30, 0, 0, time.UTC)
	refs := func(l budget.Limits) []budget.BucketRef {
		return []budget.BucketRef{{Scope: budget.ScopeAgent, Limits: l}}
	}
	d := budget.Decision{FailedScope: budget.ScopeAgent, RemainingUSD: 0.004}
	cases := map[string]budget.Limits{
		"Not enough left in your $0.50 cap ($0.004 left). It resets at 00:00 UTC.": {DollarLimit: 0.5, WindowSeconds: 86400},
		"It does not reset.":    {DollarLimit: 200},
		"It refills gradually.": {DollarLimit: 25, RefillUSDPerSec: 0.001},
		"your cap is $0.":       {DollarLimit: 1e-9},
	}
	for want, l := range cases {
		if got := blockedMessage(refs(l), d, 0, now); !strings.Contains(got, want) {
			t.Errorf("got %q, want it to contain %q", got, want)
		}
	}
}

func TestHasTools(t *testing.T) {
	for raw, want := range map[string]bool{`[{"type":"function"}]`: true, `[]`: false, `null`: false, ``: false} {
		req := provider.Request{Raw: map[string]json.RawMessage{}}
		if raw != "" {
			req.Raw["tools"] = json.RawMessage(raw)
		}
		if got := hasTools(req); got != want {
			t.Errorf("tools=%q: got %v, want %v", raw, got, want)
		}
	}
}

func TestUSD_ShowsTinyAmounts(t *testing.T) {
	for in, want := range map[float64]string{0: "$0.00", -1: "$0.00", 0.002: "$0.002", 0.0137: "$0.0137", 0.05: "$0.05", 0.5: "$0.50", 0.00001: "$0.00", 12.345: "$12.35"} {
		if got := usd(in); got != want {
			t.Errorf("usd(%v) = %q, want %q", in, got, want)
		}
	}
}

func TestBlockedMessage_SaysWhatTheCallNeeded(t *testing.T) {
	refs := []budget.BucketRef{{Scope: budget.ScopeAgent, Limits: budget.Limits{DollarLimit: 0.002}}}
	d := budget.Decision{Reason: budget.ReasonOverAgentBudget, FailedScope: budget.ScopeAgent, RemainingUSD: 0.002}
	got := blockedMessage(refs, d, 0.0098, time.Now())
	want := "Not enough left in your $0.002 cap ($0.002 left; this call could cost up to $0.0098 with the longest reply it asked for. A cheaper model may fit). It does not reset."
	if !strings.Contains(got, want) {
		t.Errorf("got %q", got)
	}
}
