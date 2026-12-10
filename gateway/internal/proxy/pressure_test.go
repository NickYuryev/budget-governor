package proxy

import (
	"testing"

	"github.com/NickYuryev/budget-governor/gateway/internal/budget"
)

func TestNothingCanFit(t *testing.T) {
	tokens := []budget.BucketRef{{Scope: budget.ScopeTenant, Limits: budget.Limits{TokenLimit: 10000}}}
	dollars := []budget.BucketRef{{Scope: budget.ScopeTenant, Limits: budget.Limits{DollarLimit: 1}}}
	// mock-small: 100 in + 64 out = $0.0000534, the cheapest retry for mock-large.
	cases := []struct {
		name string
		refs []budget.BucketRef
		d    budget.Decision
		want bool
	}{
		{"tokens exhausted", tokens, budget.Decision{FailedScope: budget.ScopeTenant, RemainingTokens: 150}, true},
		{"tokens enough for a short reply", tokens, budget.Decision{FailedScope: budget.ScopeTenant, RemainingTokens: 400}, false},
		{"dollars below cheapest retry", dollars, budget.Decision{FailedScope: budget.ScopeTenant, RemainingUSD: 0.00004}, true},
		{"dollars cover a cheaper model", dollars, budget.Decision{FailedScope: budget.ScopeTenant, RemainingUSD: 0.001}, false},
		{"other scope failed", tokens, budget.Decision{FailedScope: budget.ScopeAgent, RemainingTokens: 0}, false},
	}
	for _, c := range cases {
		if got := nothingCanFit(c.refs, c.d, "mock-large", 100, 64); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
