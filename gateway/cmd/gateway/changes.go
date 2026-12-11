package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/lib/pq"
)

// listenForConfigChanges reloads budgets or drops cached keys as soon as
// Postgres reports a change (migration 0002's triggers). The caches'
// own timers stay as the fallback if a notification is ever missed.
func listenForConfigChanges(ctx context.Context, dsn string, logger *slog.Logger, reloadBudgets func(context.Context) error, flushKeys func()) {
	l := pq.NewListener(dsn, time.Second, 30*time.Second, func(ev pq.ListenerEventType, err error) {
		if err != nil {
			logger.Warn("config change listener", "event", ev, "error", err)
		}
	})
	defer l.Close()
	if err := l.Listen("bg_config_changed"); err != nil {
		logger.Error("config change listener disabled, falling back to cache timers", "error", err)
		return
	}
	for {
		var n *pq.Notification
		select {
		case <-ctx.Done():
			return
		case n = <-l.Notify:
		case <-time.After(90 * time.Second):
			go l.Ping() // detects a dead connection so pq reconnects
			continue
		}
		// nil means pq reconnected and may have missed changes: reload both.
		budgets, keys := n == nil || n.Extra == "budgets", n == nil || n.Extra == "api_keys"
		// Coalesce a burst (a new team writes several rows) into one reload.
		for drained := false; !drained; {
			select {
			case m := <-l.Notify:
				budgets = budgets || m == nil || m.Extra == "budgets"
				keys = keys || m == nil || m.Extra == "api_keys"
			default:
				drained = true
			}
		}
		if keys {
			flushKeys()
		}
		if budgets {
			if err := reloadBudgets(ctx); err != nil {
				logger.Warn("budget reload after change failed", "error", err)
			}
		}
	}
}
