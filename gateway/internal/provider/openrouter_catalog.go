package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"
	"sync/atomic"
)

// openRouterPrices holds the prices synced from OpenRouter's model list,
// keyed by full vendor/model ID. Swapped whole on each sync.
var openRouterPrices atomic.Pointer[map[string]PricePerMillion]

func syncedPrice(model string) (PricePerMillion, bool) {
	if m := openRouterPrices.Load(); m != nil {
		p, ok := (*m)[model]
		return p, ok
	}
	return PricePerMillion{}, false
}

// ParseOpenRouterCatalog turns a GET /api/v1/models body into prices for
// the models matching one of allow (path.Match globs, e.g. "openai/*").
// Models it can't put a price on ahead of time are left out: routers with
// a negative ("variable") price and models with a per-request fee.
func ParseOpenRouterCatalog(body []byte, allow []string) (map[string]PricePerMillion, error) {
	var catalog struct {
		Data []struct {
			ID      string `json:"id"`
			Pricing struct {
				Prompt         string  `json:"prompt"`
				Completion     string  `json:"completion"`
				Request        string  `json:"request"`
				InputCacheRead *string `json:"input_cache_read"`
			} `json:"pricing"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &catalog); err != nil {
		return nil, fmt.Errorf("openrouter catalog: %w", err)
	}
	perM := func(v string) float64 {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return -1
		}
		return f * 1_000_000
	}
	out := map[string]PricePerMillion{}
	for _, m := range catalog.Data {
		if !matchesAny(m.ID, allow) {
			continue
		}
		in, outP := perM(m.Pricing.Prompt), perM(m.Pricing.Completion)
		if in < 0 || outP < 0 || perM(m.Pricing.Request) > 0 {
			continue
		}
		cached := in // no cache-read price listed: OpenRouter bills cached tokens at full rate
		if c := m.Pricing.InputCacheRead; c != nil && perM(*c) >= 0 {
			cached = perM(*c)
		}
		out[m.ID] = PricePerMillion{Input: in, CachedInput: cached, Output: outP}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("openrouter catalog: no usable models match %v", allow)
	}
	return out, nil
}

func matchesAny(id string, patterns []string) bool {
	for _, p := range patterns {
		if ok, _ := path.Match(p, id); ok || p == "*" {
			return true
		}
	}
	return false
}

// SyncOpenRouterCatalog fetches baseURL/models (public, no key needed) and
// replaces the synced prices. On error the previous prices stay.
func SyncOpenRouterCatalog(ctx context.Context, client *http.Client, baseURL string, allow []string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/models", nil)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("openrouter catalog: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("openrouter catalog: status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return 0, fmt.Errorf("openrouter catalog: %w", err)
	}
	prices, err := ParseOpenRouterCatalog(body, allow)
	if err != nil {
		return 0, err
	}
	openRouterPrices.Store(&prices)
	return len(prices), nil
}
