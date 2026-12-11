package proxy

import (
	"strings"

	"github.com/NickYuryev/budget-governor/gateway/internal/provider"
)

// ProviderRouter selects which upstream provider.Provider handles a given
// model name. Kept as its own tiny type (rather than a switch inlined in
// the handler) so it's trivial to unit test and to extend with new
// providers without touching request-handling logic.
type ProviderRouter struct {
	// Families with a working upstream ("openai", "anthropic",
	// "openrouter", "mock"); nil allows every family (tests).
	Families   map[string]bool
	OpenAI     provider.Provider
	Anthropic  provider.Provider
	OpenRouter provider.Provider
	Mock       provider.Provider
	// SimulateOpenRouter serves OpenRouter model IDs from the mock
	// provider (same names and prices, no real calls, no spend).
	SimulateOpenRouter bool
}

// Select returns the provider.Provider that owns model, based on the
// model name's family prefix -- the same convention used by
// internal/provider/pricing.go's modelFamily.
func (r ProviderRouter) Select(model string) provider.Provider {
	if provider.IsOpenRouterModel(model) {
		if r.SimulateOpenRouter {
			return r.Mock
		}
		return r.OpenRouter
	}
	m := provider.NormalizeModel(model)
	switch {
	case strings.HasPrefix(m, "mock-"):
		return r.Mock
	case strings.HasPrefix(m, "claude-"):
		return r.Anthropic
	case strings.HasPrefix(m, "gpt-"), strings.HasPrefix(m, "o1"), strings.HasPrefix(m, "o3"), strings.HasPrefix(m, "o4"):
		return r.OpenAI
	default:
		// Unknown model families default to the mock provider rather
		// than erroring, so a demo/test model name always "just works"
		// against the offline path.
		return r.Mock
	}
}

// Available reports whether model can be served for real: it has a price
// (so it is capped) and its upstream is configured.
func (r ProviderRouter) Available(model string) bool {
	if _, ok := provider.Price(model); !ok {
		return false
	}
	return r.Families == nil || r.Families[provider.Family(model)]
}

// Models lists the available models, sorted.
func (r ProviderRouter) Models() []string {
	var out []string
	for _, m := range provider.Models() {
		if r.Available(m) {
			out = append(out, m)
		}
	}
	return out
}

// closestModel suggests the available model nearest to a mistyped name,
// or "" when nothing is close (more than a third of the name differs).
func (r ProviderRouter) closestModel(model string) string {
	best, bestDist := "", len(model)/3+1
	for _, m := range r.Models() {
		if d := editDistance(model, m); d < bestDist {
			best, bestDist = m, d
		}
	}
	return best
}

func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}
