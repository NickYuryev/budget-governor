package proxy

import (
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
