package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/NickYuryev/budget-governor/gateway/internal/budget"
	"github.com/NickYuryev/budget-governor/gateway/internal/provider"
)

// hasTools reports whether the client sent tool definitions, which marks an
// agent request (opencode, aider, ...) rather than a plain chat call.
func hasTools(req provider.Request) bool {
	t := bytes.TrimSpace(req.Raw["tools"])
	return len(t) > 0 && !bytes.Equal(t, []byte("null")) && !bytes.Equal(t, []byte("[]"))
}

func shortModel(m string) string { return m[strings.LastIndex(m, "/")+1:] }

// usd shows cents, plus up to two more digits under $1 so tiny caps
// ($0.002) don't read as $0.00.
func usd(v float64) string {
	if v >= 1 || v <= 0 {
		return fmt.Sprintf("$%.2f", max(0, v))
	}
	s := strings.TrimRight(fmt.Sprintf("%.4f", v), "0")
	if len(s) < 4 { // "0.5" -> "0.50"
		s += strings.Repeat("0", 4-len(s))
	}
	return "$" + s
}

// leftText takes the balance from before this call: after it, the call's
// worst-case reservation is held back and the figure would read too low.
func leftText(remainingUSD float64) string {
	if remainingUSD <= 0 {
		return ""
	}
	return " You had " + usd(remainingUSD) + " left."
}

// The notices are prepended to the reply's text, the one place every chat
// client shows, so a reroute or a shortened reply is never silent.
func rerouteNotice(from, to string, remainingUSD float64) string {
	return fmt.Sprintf("[Budget Governor] Near your cap: this reply is from %s instead of %s.%s\n\n", shortModel(to), shortModel(from), leftText(remainingUSD))
}

func shortenedNotice(maxTokens int64, remainingUSD float64) string {
	return fmt.Sprintf("[Budget Governor] Near your cap: this reply is limited to %d tokens.%s\n\n", maxTokens, leftText(remainingUSD))
}

// blockedMessage is the error text a client shows when a call is refused.
// needUSD is the call's worst case (prompt plus the longest reply it asked
// for): without it "$0.002 left" reads as if the call should have fit.
func blockedMessage(refs []budget.BucketRef, d budget.Decision, needUSD float64, now time.Time) string {
	var ref *budget.BucketRef
	for i := range refs {
		if refs[i].Scope == d.FailedScope {
			ref = &refs[i]
		}
	}
	if ref == nil {
		return "Budget Governor: budget exceeded (" + string(d.Reason) + ")."
	}
	l := ref.Limits
	limit := fmt.Sprintf("%d-token", l.TokenLimit)
	left := fmt.Sprintf("%d tokens", max(0, int64(d.RemainingTokens)))
	if l.DollarLimit > 0 {
		limit = usd(l.DollarLimit)
		left = usd(d.RemainingUSD)
	}
	whose := map[budget.Scope]string{
		budget.ScopeAgent:  "your",
		budget.ScopeTenant: "your team's",
		budget.ScopeTask:   "this task's",
	}[ref.Scope]
	if l.DollarLimit > 0 && l.DollarLimit < 0.000001 { // a $0 cap (see configcache): closed, not used up
		if ref.Scope == budget.ScopeTenant {
			return "Budget Governor: your team's budget is closed. Ask your team admin if it should be open."
		}
		return "Budget Governor: " + whose + " cap is $0. Ask your team admin to raise it."
	}
	who := "Not enough left in " + whose + " " + limit + " cap (" + left + " left"
	if l.DollarLimit > 0 && needUSD > d.RemainingUSD && d.RemainingUSD > 0 {
		who += "; this call could cost up to " + usd(needUSD) + " with the longest reply it asked for. A cheaper model may fit"
	}
	who += ")"
	var when string
	switch {
	case l.RefillTokensPerSec > 0 || l.RefillUSDPerSec > 0:
		when = "It refills gradually."
	case l.WindowSeconds > 0:
		next := time.Unix((now.Unix()/l.WindowSeconds+1)*l.WindowSeconds, 0).UTC()
		when = "It resets at " + next.Format("15:04 UTC")
		if next.Sub(now) > 24*time.Hour {
			when += next.Format(" on Jan 2")
		}
		when += "."
	default:
		when = "It does not reset."
	}
	return "Budget Governor: " + who + ". " + when + " Ask your team admin to raise it."
}

// injectNotice prepends notice to the first choice's message text in an
// OpenAI chat.completion body. On any unexpected shape it returns raw
// unchanged: the notice is best effort, the reply is not.
func injectNotice(raw json.RawMessage, notice string) json.RawMessage {
	var obj map[string]json.RawMessage
	var choices []map[string]json.RawMessage
	var msg map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || json.Unmarshal(obj["choices"], &choices) != nil || len(choices) == 0 ||
		json.Unmarshal(choices[0]["message"], &msg) != nil {
		return raw
	}
	var content *string
	if json.Unmarshal(msg["content"], &content) != nil {
		return raw // content parts, not a string
	}
	text := notice
	if content != nil {
		text += *content
	}
	msg["content"], _ = json.Marshal(text)
	choices[0]["message"], _ = json.Marshal(msg)
	obj["choices"], _ = json.Marshal(choices)
	out, err := json.Marshal(obj)
	if err != nil {
		return raw
	}
	return out
}
