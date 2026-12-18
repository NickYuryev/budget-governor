package budget

import (
	"context"
	"database/sql"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func newTestEnforcer(t *testing.T) (*Enforcer, *miniredis.Miniredis) {
	t.Helper()
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("start miniredis: %v", err)
	}
	t.Cleanup(mr.Close)

	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { rdb.Close() })

	e := NewEnforcer(rdb, 3600)
	if err := e.LoadScript(context.Background()); err != nil {
		t.Fatalf("load script: %v", err)
	}
	return e, mr
}

func tenantOnlyRefs(tenantID string, tokenLimit int64, refillPerSec float64) []BucketRef {
	return []BucketRef{
		{
			Scope: ScopeTenant,
			Key:   Key(tenantID, "-", "-", ScopeTenant),
			Limits: Limits{
				TokenLimit:         tokenLimit,
				RefillTokensPerSec: refillPerSec,
			},
		},
	}
}

func TestCheckAndDecrement_AllowsWithinBudget(t *testing.T) {
	e, _ := newTestEnforcer(t)
	refs := tenantOnlyRefs("acme", 1000, 0)

	d, err := e.CheckAndDecrement(context.Background(), refs, 100, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !d.Allowed {
		t.Fatalf("expected allowed, got rejected: %+v", d)
	}
	if d.RemainingTokens != 900 {
		t.Errorf("remaining = %v, want 900", d.RemainingTokens)
	}
}

func TestCheckAndDecrement_RejectsOverBudget(t *testing.T) {
	e, _ := newTestEnforcer(t)
	refs := tenantOnlyRefs("acme", 100, 0)

	d, err := e.CheckAndDecrement(context.Background(), refs, 500, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if d.Allowed {
		t.Fatal("expected rejection, got allowed")
	}
	if d.Reason != ReasonOverTenantBudget {
		t.Errorf("reason = %q, want over_tenant_budget", d.Reason)
	}
	if d.RemainingTokens != 100 {
		t.Errorf("remaining should be untouched at 100, got %v", d.RemainingTokens)
	}

	// Rejected request must not have decremented anything.
	d2, err := e.CheckAndDecrement(context.Background(), refs, 100, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !d2.Allowed || d2.RemainingTokens != 0 {
		t.Errorf("expected full 100 tokens still available, got %+v", d2)
	}
}

func TestCheckAndDecrement_ZeroBudget(t *testing.T) {
	e, _ := newTestEnforcer(t)
	refs := tenantOnlyRefs("broke-tenant", 0, 0) // TokenLimit=0 means "not enforced"

	// A zero *limit* means the dimension isn't enforced -- verify a
	// tenant with an explicit, enforced, exhausted budget (limit=10,
	// already spent) rejects correctly instead.
	exhausted := []BucketRef{
		{
			Scope:  ScopeTenant,
			Key:    Key("broke-tenant", "-", "-", ScopeTenant),
			Limits: Limits{TokenLimit: 10},
		},
	}
	d, err := e.CheckAndDecrement(context.Background(), exhausted, 10, 0)
	if err != nil || !d.Allowed {
		t.Fatalf("expected initial spend to succeed: allowed=%v err=%v", d.Allowed, err)
	}
	d2, err := e.CheckAndDecrement(context.Background(), exhausted, 1, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if d2.Allowed {
		t.Fatal("expected rejection once budget is fully exhausted")
	}
	if d2.RemainingTokens != 0 {
		t.Errorf("remaining = %v, want 0", d2.RemainingTokens)
	}

	// refs with TokenLimit=0 (unenforced) should always allow, regardless
	// of how many tokens are requested.
	d3, err := e.CheckAndDecrement(context.Background(), refs, 1_000_000, 0)
	if err != nil || !d3.Allowed {
		t.Fatalf("expected unenforced dimension to always allow: %+v err=%v", d3, err)
	}
}

func TestCheckAndDecrement_Refill(t *testing.T) {
	e, mr := newTestEnforcer(t)
	// 10 tokens/sec refill, 100 token ceiling.
	refs := tenantOnlyRefs("acme", 100, 10)

	// The Lua script sources "now" from Redis's own TIME command (not
	// the client's clock, see checkAndDecrement.lua's clock-skew
	// rationale), so the test controls time via miniredis's SetTime
	// rather than FastForward (which only decays key TTLs, not TIME).
	t0 := time.Now()
	mr.SetTime(t0)

	d, err := e.CheckAndDecrement(context.Background(), refs, 100, 0)
	if err != nil || !d.Allowed {
		t.Fatalf("expected initial spend to succeed: %+v err=%v", d, err)
	}
	d2, _ := e.CheckAndDecrement(context.Background(), refs, 1, 0)
	if d2.Allowed {
		t.Fatal("expected rejection immediately after exhausting budget")
	}

	// Advance Redis's clock by 5 seconds -> 50 tokens should have refilled.
	mr.SetTime(t0.Add(5 * time.Second))

	d3, err := e.CheckAndDecrement(context.Background(), refs, 40, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !d3.Allowed {
		t.Fatalf("expected refill to allow a 40-token request after 5s at 10/s: %+v", d3)
	}
	if d3.RemainingTokens != 10 {
		t.Errorf("remaining = %v, want 10 (50 refilled - 40 spent)", d3.RemainingTokens)
	}

	// Refill must not exceed the configured ceiling even after a long
	// idle period.
	mr.SetTime(t0.Add(1 * time.Hour))
	d4, err := e.CheckAndDecrement(context.Background(), refs, 100, 0)
	if err != nil || !d4.Allowed {
		t.Fatalf("expected full refill up to ceiling: %+v err=%v", d4, err)
	}
	if d4.RemainingTokens != 0 {
		t.Errorf("remaining = %v, want 0 (100 ceiling - 100 spent)", d4.RemainingTokens)
	}
}

func TestCheckAndDecrement_NestedScopesTaskFailsBeforeTenant(t *testing.T) {
	e, _ := newTestEnforcer(t)
	refs := []BucketRef{
		{Scope: ScopeTask, Key: Key("acme", "agent-1", "task-1", ScopeTask), Limits: Limits{TokenLimit: 5}},
		{Scope: ScopeAgent, Key: Key("acme", "agent-1", "", ScopeAgent), Limits: Limits{TokenLimit: 1000}},
		{Scope: ScopeTenant, Key: Key("acme", "", "", ScopeTenant), Limits: Limits{TokenLimit: 1000}},
	}

	d, err := e.CheckAndDecrement(context.Background(), refs, 50, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if d.Allowed {
		t.Fatal("expected rejection: task budget (5) < requested (50)")
	}
	if d.Reason != ReasonOverTaskBudget {
		t.Errorf("reason = %q, want over_task_budget", d.Reason)
	}

	// Confirm the agent/tenant buckets were NOT decremented despite
	// being individually sufficient -- atomicity across nested scopes.
	agentTenantRefs := refs[1:]
	d2, err := e.CheckAndDecrement(context.Background(), agentTenantRefs, 1000, 0)
	if err != nil || !d2.Allowed {
		t.Fatalf("expected agent+tenant buckets untouched and able to absorb full 1000: %+v err=%v", d2, err)
	}
}

func TestCheckAndDecrement_ConcurrentRequestsNeverOverspend(t *testing.T) {
	e, _ := newTestEnforcer(t)
	refs := tenantOnlyRefs("acme", 1000, 0)

	const workers = 50
	const perWorker = 30 // 50*30 = 1500 requested against a 1000 budget
	var wg sync.WaitGroup
	var mu sync.Mutex
	allowedCount := 0

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d, err := e.CheckAndDecrement(context.Background(), refs, perWorker, 0)
			if err != nil {
				t.Errorf("unexpected error: %v", err)
				return
			}
			if d.Allowed {
				mu.Lock()
				allowedCount++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	// Exactly floor(1000/30) = 33 requests should have been admitted;
	// any more would mean the bucket over-spent under concurrency.
	want := 1000 / perWorker
	if allowedCount != want {
		t.Errorf("allowedCount = %d, want exactly %d (over- or under-admission indicates a race)", allowedCount, want)
	}
}

func TestReconcile_RefundsOverEstimate(t *testing.T) {
	e, _ := newTestEnforcer(t)
	refs := tenantOnlyRefs("acme", 1000, 0)

	d, err := e.CheckAndDecrement(context.Background(), refs, 200, 0) // estimate: 200
	if err != nil || !d.Allowed {
		t.Fatalf("expected allowed: %+v err=%v", d, err)
	}
	if d.RemainingTokens != 800 {
		t.Fatalf("remaining after estimate = %v, want 800", d.RemainingTokens)
	}

	// Actual usage came in lower than estimated (120 vs 200) -- refund 80.
	if err := e.Reconcile(context.Background(), refs, 200, 0, 120, 0); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	d2, err := e.CheckAndDecrement(context.Background(), refs, 880, 0)
	if err != nil || !d2.Allowed {
		t.Fatalf("expected 880 available after refund (800+80): %+v err=%v", d2, err)
	}
	if d2.RemainingTokens != 0 {
		t.Errorf("remaining = %v, want 0", d2.RemainingTokens)
	}
}

// Redis truncates Lua numbers to integers in script replies, so remaining
// dollars must come back as strings or $0.75 reads as 0.
func TestCheckAndDecrement_FractionalDollarsSurvive(t *testing.T) {
	e, _ := newTestEnforcer(t)
	refs := []BucketRef{{Scope: ScopeTenant, Key: Key("acme", "-", "-", ScopeTenant), Limits: Limits{DollarLimit: 1}}}

	d, err := e.CheckAndDecrement(context.Background(), refs, 10, 0.25)
	if err != nil || !d.Allowed {
		t.Fatalf("expected allowed: %+v %v", d, err)
	}
	if d.RemainingUSD != 0.75 {
		t.Errorf("allowed: remaining usd = %v, want 0.75", d.RemainingUSD)
	}

	d, err = e.CheckAndDecrement(context.Background(), refs, 10, 0.9)
	if err != nil || d.Allowed {
		t.Fatalf("expected rejected: %+v %v", d, err)
	}
	if d.RemainingUSD != 0.75 {
		t.Errorf("rejected: remaining usd = %v, want 0.75", d.RemainingUSD)
	}
}

func dollarRefs(limit float64, refillPerSec float64, window int64) []BucketRef {
	return []BucketRef{{Scope: ScopeAgent, Key: Key("acme", "bob", "-", ScopeAgent),
		Limits: Limits{DollarLimit: limit, RefillUSDPerSec: refillPerSec, WindowSeconds: window}}}
}

// The cap is on spend: lowering it below what was already spent must block
// at once, and raising it must free exactly the difference.
func TestCheckAndDecrement_LoweredCapCountsSpendAlreadyMade(t *testing.T) {
	e, _ := newTestEnforcer(t)
	ctx := context.Background()
	if d, err := e.CheckAndDecrement(ctx, dollarRefs(0.50, 0, 0), 0, 0.03); err != nil || !d.Allowed {
		t.Fatalf("spend under the original cap: %+v err=%v", d, err)
	}
	d, err := e.CheckAndDecrement(ctx, dollarRefs(0.01, 0, 0), 0, 0.0005)
	if err != nil || d.Allowed {
		t.Fatalf("cap lowered to $0.01 after $0.03 spent must block: %+v err=%v", d, err)
	}
	if d.RemainingTokens != 0 {
		t.Errorf("remaining tokens = %v, want 0 for an unenforced token limit", d.RemainingTokens)
	}
	if d.RemainingUSD > -0.0199 || d.RemainingUSD < -0.0201 {
		t.Errorf("remaining = %v, want -0.02 (0.01 cap - 0.03 spent)", d.RemainingUSD)
	}
	if d, _ := e.CheckAndDecrement(ctx, dollarRefs(0.05, 0, 0), 0, 0.02); !d.Allowed {
		t.Fatalf("cap raised to $0.05 must allow $0.02 more: %+v", d)
	}
	if d, _ := e.CheckAndDecrement(ctx, dollarRefs(0.05, 0, 0), 0, 0.001); d.Allowed {
		t.Fatalf("$0.05 cap fully spent must block: %+v", d)
	}
}

// No refill and a window: spend resets at the window boundary, not before.
func TestCheckAndDecrement_FixedWindowResets(t *testing.T) {
	e, mr := newTestEnforcer(t)
	ctx := context.Background()
	day := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	mr.SetTime(day)
	refs := dollarRefs(1.00, 0, 86400)
	if d, _ := e.CheckAndDecrement(ctx, refs, 0, 1.00); !d.Allowed {
		t.Fatalf("first spend: %+v", d)
	}
	mr.SetTime(day.Add(14 * time.Hour)) // 23:00, same UTC day
	if d, _ := e.CheckAndDecrement(ctx, refs, 0, 0.01); d.Allowed {
		t.Fatalf("same day must still be blocked: %+v", d)
	}
	mr.SetTime(day.Add(15*time.Hour + time.Minute)) // 00:01 next UTC day
	if d, _ := e.CheckAndDecrement(ctx, refs, 0, 1.00); !d.Allowed {
		t.Fatalf("new day must reset spend: %+v", d)
	}
}

// No refill and no window: an event total that never resets.
func TestCheckAndDecrement_TotalNeverResets(t *testing.T) {
	e, mr := newTestEnforcer(t)
	ctx := context.Background()
	t0 := time.Now()
	mr.SetTime(t0)
	refs := dollarRefs(2.00, 0, 0)
	if d, _ := e.CheckAndDecrement(ctx, refs, 0, 2.00); !d.Allowed {
		t.Fatalf("first spend: %+v", d)
	}
	mr.SetTime(t0.Add(30 * 24 * time.Hour))
	if d, _ := e.CheckAndDecrement(ctx, refs, 0, 0.01); d.Allowed {
		t.Fatalf("a total must not reset: %+v", d)
	}
}

// Buckets written by the old remaining-balance script keep their spend.
func TestCheckAndDecrement_MigratesRemainingBalanceState(t *testing.T) {
	e, mr := newTestEnforcer(t)
	ctx := context.Background()
	refs := dollarRefs(1.00, 0, 86400)
	mr.HSet(refs[0].Key, "usd_remaining", "0.25", "tokens_remaining", "0", "last_refill_ts", "1")
	if d, _ := e.CheckAndDecrement(ctx, refs, 0, 0.30); d.Allowed {
		t.Fatalf("only $0.25 was left before the upgrade: %+v", d)
	}
	d, _ := e.CheckAndDecrement(ctx, refs, 0, 0.25)
	if !d.Allowed || d.RemainingUSD > 1e-9 || d.RemainingUSD < -1e-9 {
		t.Fatalf("$0.25 must fit exactly: %+v", d)
	}
	if mr.HGet(refs[0].Key, "usd_remaining") != "" {
		t.Error("old field must be removed after the first write")
	}
}

func TestCheckAndDecrement_IdleTotalIsNotForgotten(t *testing.T) {
	e, mr := newTestEnforcer(t) // state TTL: 1 hour
	total := []BucketRef{{Scope: ScopeTenant, Key: "total", Limits: Limits{DollarLimit: 10}}}
	weekly := []BucketRef{{Scope: ScopeTenant, Key: "weekly", Limits: Limits{DollarLimit: 10, WindowSeconds: 7 * 86400}}}
	daily := []BucketRef{{Scope: ScopeTenant, Key: "total", Limits: Limits{DollarLimit: 10, WindowSeconds: 86400}}}
	ctx := context.Background()
	for _, refs := range [][]BucketRef{daily, total, weekly} { // daily first: switching to a total must drop its TTL
		if d, err := e.CheckAndDecrement(ctx, refs, 0, 4); err != nil || !d.Allowed {
			t.Fatalf("%+v %v", d, err)
		}
	}
	if ttl := mr.TTL("total"); ttl != 0 {
		t.Errorf("total has TTL %s: an idle event budget would reset itself", ttl)
	}
	if ttl := mr.TTL("weekly"); ttl < 7*24*time.Hour {
		t.Errorf("weekly TTL = %s, shorter than its window", ttl)
	}
}

func TestLimitsFromRow_ZeroDollarCapBlocks(t *testing.T) {
	e, _ := newTestEnforcer(t)
	l := limitsFromRow(row{DollarLimit: sql.NullFloat64{Float64: 0, Valid: true}})
	d, err := e.CheckAndDecrement(context.Background(), []BucketRef{{Scope: ScopeAgent, Key: "paused", Limits: l}}, 10, 0.00001)
	if err != nil || d.Allowed {
		t.Errorf("a $0 cap must block, got %+v %v", d, err)
	}
}
