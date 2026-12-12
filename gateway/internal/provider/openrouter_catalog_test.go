package provider

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"
)

const catalogFixture = `{"data":[
 {"id":"anthropic/claude-sonnet-4.5","pricing":{"prompt":"0.000003","completion":"0.000015","input_cache_read":"0.0000003","overrides":[{"min_prompt_tokens":200000}]}},
 {"id":"meta-llama/llama-3.3-70b","pricing":{"prompt":"0.0000001","completion":"0.0000003"}},
 {"id":"openrouter/auto","pricing":{"prompt":"-1","completion":"-1"}},
 {"id":"perplexity/sonar","pricing":{"prompt":"0.000001","completion":"0.000001","request":"0.005"}},
 {"id":"openai/gpt-4.1-mini","pricing":{"prompt":"0.0000005","completion":"0.000002"}}
]}`

func TestParseOpenRouterCatalog(t *testing.T) {
	got, err := ParseOpenRouterCatalog([]byte(catalogFixture), []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["openrouter/auto"]; ok {
		t.Error("variable-price router must be left out")
	}
	if _, ok := got["perplexity/sonar"]; ok {
		t.Error("per-request-fee model must be left out")
	}
	if p := got["anthropic/claude-sonnet-4.5"]; math.Abs(p.Input-3) > 1e-9 || math.Abs(p.CachedInput-0.3) > 1e-9 || math.Abs(p.Output-15) > 1e-9 {
		t.Errorf("sonnet price = %+v", p)
	}
	if p := got["meta-llama/llama-3.3-70b"]; p.CachedInput != p.Input {
		t.Errorf("no cache price listed: cached must bill at input rate, got %+v", p)
	}
	only, _ := ParseOpenRouterCatalog([]byte(catalogFixture), []string{"anthropic/*"})
	if len(only) != 1 {
		t.Errorf("allow anthropic/* gave %v", only)
	}
	if _, err := ParseOpenRouterCatalog([]byte(catalogFixture), []string{"nobody/*"}); err == nil {
		t.Error("an allowlist matching nothing must be an error, not an empty catalog")
	}
}

func TestSyncOpenRouterCatalog_PricesAndListsModels(t *testing.T) {
	t.Cleanup(func() { openRouterPrices.Store(nil) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(catalogFixture))
	}))
	defer srv.Close()
	if _, err := SyncOpenRouterCatalog(context.Background(), srv.Client(), srv.URL, []string{"*"}); err != nil {
		t.Fatal(err)
	}
	if !IsOpenRouterModel("anthropic/claude-sonnet-4.5") || Family("anthropic/claude-sonnet-4.5") != "openrouter" {
		t.Error("synced model must route to OpenRouter")
	}
	if p, _ := Price("openai/gpt-4.1-mini"); math.Abs(p.Input-0.5) > 1e-9 {
		t.Errorf("synced price must beat the built-in table, got %+v", p)
	}
	if !slices.Contains(Models(), "meta-llama/llama-3.3-70b") || !slices.Contains(Models(), "mock-small") {
		t.Error("Models() must list synced and built-in models")
	}
	if alts := CheaperAlternatives("anthropic/claude-sonnet-4.5"); !slices.Contains(alts, "mistralai/mistral-small-3.2-24b-instruct") || slices.Contains(alts, "meta-llama/llama-3.3-70b") {
		t.Errorf("reroute targets stay the built-in ladder, got %v", alts)
	}
	// A failed sync keeps the previous prices.
	if _, err := SyncOpenRouterCatalog(context.Background(), srv.Client(), srv.URL+"/nope", []string{"*"}); err == nil || !IsOpenRouterModel("meta-llama/llama-3.3-70b") {
		t.Error("failed sync must error and keep the old catalog")
	}
}

func TestOpenAIUsage_PrefersReportedCost(t *testing.T) {
	u := openAIUsage{PromptTokens: 1000, CompletionTokens: 100, Cost: 0.0123}
	if got := u.costUSD("mistralai/mistral-nemo"); got != 0.0123 {
		t.Errorf("reported cost ignored: %v", got)
	}
	u.Cost = 0
	u.PromptTokensDetails.CachedTokens = 1000
	if got, want := u.costUSD("openai/gpt-4.1-mini"), (1000*0.10+100*1.60)/1e6; math.Abs(got-want) > 1e-12 {
		t.Errorf("priced cost = %v, want %v (cached tokens at cache rate)", got, want)
	}
}

// testdata/openrouter_models.json is OpenRouter's real list (ids and
// pricing only, 2026-12-12), so a format change there fails here first.
func TestParseOpenRouterCatalog_RealSnapshot(t *testing.T) {
	body, err := os.ReadFile("testdata/openrouter_models.json")
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseOpenRouterCatalog(body, []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) < 400 {
		t.Errorf("only %d models priced", len(got))
	}
	if p := got["openai/gpt-4.1-mini"]; math.Abs(p.Input-0.4) > 1e-9 || math.Abs(p.Output-1.6) > 1e-9 {
		t.Errorf("gpt-4.1-mini = %+v", p)
	}
}
