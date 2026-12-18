-- checkAndDecrement.lua
--
-- Atomically evaluates and, if all pass, decrements every applicable
-- budget bucket (task -> agent -> tenant, most-specific first) for a
-- single LLM call, in one Redis round trip. Either every bucket in KEYS
-- is decremented, or none is -- there is no partial-decrement state a
-- concurrent request could observe.
--
-- Why lazy refill computed here instead of a background refill worker:
-- a worker would need to tick every bucket in existence on a fixed
-- schedule regardless of traffic, and would be one more thing that can
-- fall behind/crash without anyone noticing until budgets look wrong.
-- Computing "spend as of right now" from last_ts on
-- every check is O(1), needs no scheduler, and is self-correcting -- a
-- bucket nobody has touched in an hour just quietly refills to full the
-- next time anyone asks, without a worker having "wasted" 3600 ticks on
-- it.
--
-- KEYS[i]  = bucket state hash key, i = 1..N, most-specific scope first
--            (e.g. task, then agent, then tenant -- whichever exist).
--            Hash fields: tokens_spent, usd_spent, last_ts, window_start
-- ARGV[1]  = requested_tokens (integer, pre-flight estimate)
-- ARGV[2]  = requested_usd (number, 0 if the model is unpriced)
-- ARGV[3]  = state_ttl_seconds (EXPIRE applied to touched bucket keys so
--            buckets for deleted tenants/agents don't accumulate forever;
--            at least one window long, and never for totals)
-- ARGV[3 + 5*(i-1) + 1] = token_limit for KEYS[i]      (0 = not enforced)
-- ARGV[3 + 5*(i-1) + 2] = usd_limit for KEYS[i]         (0 = not enforced)
-- ARGV[3 + 5*(i-1) + 3] = refill_tokens_per_sec for KEYS[i]
-- ARGV[3 + 5*(i-1) + 4] = refill_usd_per_sec for KEYS[i]
-- ARGV[3 + 5*(i-1) + 5] = window_seconds for KEYS[i]
--
-- The bucket records what has been SPENT, not what is left, so a limit
-- change applies to spend already made: lowering a cap below current spend
-- blocks at once, raising it frees the difference at once. Three modes:
--   refill > 0            rolling: spend decays at the refill rate
--   refill 0, window > 0  fixed window: spend resets at each epoch-aligned
--                         window boundary (86400 = each UTC day)
--   refill 0, window 0    total: spend never resets (an event budget)
--
-- Returns a flat array:
--   {1, 0, min_remaining_tokens, min_remaining_usd}                 on success
--   {0, failing_index, remaining_tokens_at_failure, remaining_usd_at_failure}
--                                                                    on rejection
-- remaining = limit - spent, and is negative once a lowered cap is below
-- what was already spent.
-- failing_index is 1-based into KEYS, indicating which scope rejected;
-- the Go caller maps that back to over_task_budget / over_agent_budget /
-- over_tenant_budget using the same order it built KEYS with. A
-- rejection purely on requested_tokens/requested_usd being negative
-- (caller bug) returns failing_index = -1.

local requested_tokens = tonumber(ARGV[1])
local requested_usd = tonumber(ARGV[2])
local state_ttl = tonumber(ARGV[3])

if requested_tokens < 0 or requested_usd < 0 then
  return {0, -1, 0, 0}
end

local time_result = redis.call('TIME')
local now = tonumber(time_result[1]) + (tonumber(time_result[2]) / 1000000)

local n = #KEYS
local spent_tokens = {}
local spent_usd = {}
local token_limits = {}
local usd_limits = {}
local windows = {}
local totals = {}

-- Phase 1: compute current spend for every bucket without mutating
-- anything yet.
for i = 1, n do
  local base = 3 + 5 * (i - 1)
  local token_limit = tonumber(ARGV[base + 1])
  local usd_limit = tonumber(ARGV[base + 2])
  local refill_tokens_per_sec = tonumber(ARGV[base + 3])
  local refill_usd_per_sec = tonumber(ARGV[base + 4])
  local window = tonumber(ARGV[base + 5])

  token_limits[i] = token_limit
  usd_limits[i] = usd_limit

  local state = redis.call('HMGET', KEYS[i], 'tokens_spent', 'usd_spent', 'last_ts', 'window_start',
    'tokens_remaining', 'usd_remaining', 'last_refill_ts')
  local tokens = tonumber(state[1])
  local usd = tonumber(state[2])
  local last_ts = tonumber(state[3])
  local window_start = tonumber(state[4])

  -- State written by the old remaining-balance script: spent = limit - remaining.
  if tokens == nil and state[5] then
    tokens = token_limit - tonumber(state[5])
  end
  if usd == nil and state[6] then
    usd = usd_limit - tonumber(state[6])
  end
  if last_ts == nil then
    last_ts = tonumber(state[7]) or now
  end
  tokens = tokens or 0
  usd = usd or 0

  local elapsed = now - last_ts
  if elapsed < 0 then
    elapsed = 0
  end
  if refill_tokens_per_sec > 0 or refill_usd_per_sec > 0 then
    tokens = tokens - elapsed * refill_tokens_per_sec
    usd = usd - elapsed * refill_usd_per_sec
    windows[i] = 0
  elseif window > 0 then
    local current = math.floor(now / window) * window
    if window_start == nil and (state[5] or state[6]) then
      window_start = current  -- migrated state: keep its spend in this window
    end
    if window_start ~= current then
      tokens, usd = 0, 0
    end
    windows[i] = current
  else
    windows[i] = 0
    totals[i] = true
  end
  -- Reconcile refunds can push spend below zero; it never counts as credit.
  if tokens < 0 then tokens = 0 end
  if usd < 0 then usd = 0 end

  spent_tokens[i] = tokens
  spent_usd[i] = usd
end

-- Phase 2: check every bucket has room before committing any
-- write. First insufficient bucket wins (most-specific scope is
-- KEYS[1], so a task-level exhaustion is reported before a tenant-level
-- one even if both would fail).
for i = 1, n do
  if (token_limits[i] > 0 and spent_tokens[i] + requested_tokens > token_limits[i]) or
     (usd_limits[i] > 0 and spent_usd[i] + requested_usd > usd_limits[i]) then
    local left_tokens, left_usd = 0, 0  -- 0 for a dimension that isn't enforced
    if token_limits[i] > 0 then left_tokens = token_limits[i] - spent_tokens[i] end
    if usd_limits[i] > 0 then left_usd = usd_limits[i] - spent_usd[i] end
    return {0, i, tostring(left_tokens), tostring(left_usd)}
  end
end

-- Phase 3: every bucket has room -- record the spend.
local min_remaining_tokens = nil
local min_remaining_usd = nil

for i = 1, n do
  local new_tokens = spent_tokens[i] + requested_tokens
  local new_usd = spent_usd[i] + requested_usd

  redis.call('HSET', KEYS[i],
    'tokens_spent', tostring(new_tokens),
    'usd_spent', tostring(new_usd),
    'last_ts', tostring(now),
    'window_start', tostring(windows[i]))
  redis.call('HDEL', KEYS[i], 'tokens_remaining', 'usd_remaining', 'last_refill_ts')
  if totals[i] then
    redis.call('PERSIST', KEYS[i])  -- expiring a never-resetting total would reset it
  elseif state_ttl > 0 then
    redis.call('EXPIRE', KEYS[i], math.max(state_ttl, tonumber(ARGV[3 + 5 * (i - 1) + 5])))
  end

  local final_tokens = token_limits[i] - new_tokens
  local final_usd = usd_limits[i] - new_usd
  if token_limits[i] > 0 and (min_remaining_tokens == nil or final_tokens < min_remaining_tokens) then
    min_remaining_tokens = final_tokens
  end
  if usd_limits[i] > 0 and (min_remaining_usd == nil or final_usd < min_remaining_usd) then
    min_remaining_usd = final_usd
  end
end

if min_remaining_tokens == nil then
  min_remaining_tokens = 0
end
if min_remaining_usd == nil then
  min_remaining_usd = 0
end

-- tostring: Redis truncates Lua numbers to integers in replies, which
-- turned $0.75 remaining into 0.
return {1, 0, tostring(min_remaining_tokens), tostring(min_remaining_usd)}
