package proxy

import (
	"math"
	"testing"

	"github.com/NickYuryev/budget-governor/gateway/internal/provider"
)

func TestSelect_OpenRouterModels(t *testing.T) {
	or := &provider.OpenAIProvider{Label: "openrouter"}
	mock := provider.NewMockProvider(0, 0)
	oa := &provider.OpenAIProvider{}
	r := ProviderRouter{OpenAI: oa, OpenRouter: or, Mock: mock}

	if got := r.Select("openai/gpt-4.1-mini"); got != or {
		t.Fatalf("OpenRouter ID should go to OpenRouter, got %s", got.Name())
	}
	if got := r.Select("gpt-4.1-mini"); got != oa {
		t.Fatalf("bare OpenAI ID should still go to OpenAI, got %s", got.Name())
	}
	r.SimulateOpenRouter = true
	if got := r.Select("mistralai/mistral-nemo"); got != mock {
		t.Fatalf("simulated OpenRouter ID should go to mock, got %s", got.Name())
	}
}

func TestCheaperAlternatives_StayOnOpenRouter(t *testing.T) {
	alts := provider.CheaperAlternatives("openai/gpt-4.1-mini")
	if len(alts) != 2 {
		t.Fatalf("want the two cheaper OpenRouter models, got %v", alts)
	}
	for _, a := range alts {
		if !provider.IsOpenRouterModel(a) {
			t.Fatalf("alternative %q left the OpenRouter family", a)
		}
	}
}

// Cached prompt tokens on OpenRouter are never free: gpt-4.1-mini bills them
// at its cache-read rate, models with no cache price at the full input rate.
func TestOpenRouterCachedTokensAreCharged(t *testing.T) {
	cases := []struct {
		model string
		want  float64
	}{
		{"openai/gpt-4.1-mini", 1_000_000 * 0.10 / 1_000_000},
		{"mistralai/mistral-nemo", 1_000_000 * 0.029 / 1_000_000},
		{"mistralai/mistral-small-3.2-24b-instruct", 1_000_000 * 0.075 / 1_000_000},
	}
	for _, c := range cases {
		if got := provider.CostUSD(c.model, 1_000_000, 1_000_000, 0); math.Abs(got-c.want) > 1e-9 {
			t.Errorf("%s: 1M cached tokens cost %v, want %v", c.model, got, c.want)
		}
	}
}

func TestProviderRouter_AvailableNeedsPriceAndConfiguredUpstream(t *testing.T) {
	r := ProviderRouter{Families: map[string]bool{"openrouter": true}}
	for model, want := range map[string]bool{
		"openai/gpt-4.1-mini":  true,  // priced, OpenRouter configured
		"openai/gpt-4.1-minii": false, // typo: unpriced, would spend uncapped
		"openai/gpt-4o-mini":   false, // priced only as OpenAI direct, no OpenAI key
		"mock-small":           false, // mock not enabled
	} {
		if got := r.Available(model); got != want {
			t.Errorf("Available(%q) = %v, want %v", model, got, want)
		}
	}
	if got := r.closestModel("openai/gpt-4.1-minii"); got != "openai/gpt-4.1-mini" {
		t.Errorf("closestModel = %q, want openai/gpt-4.1-mini", got)
	}
	if got := r.closestModel("totally-different"); got != "" {
		t.Errorf("closestModel of a far-off name = %q, want none", got)
	}
	for _, m := range r.Models() {
		if !r.Available(m) {
			t.Errorf("Models() lists unavailable %q", m)
		}
	}
}
