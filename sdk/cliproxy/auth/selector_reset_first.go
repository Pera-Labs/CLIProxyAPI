package auth

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// resetFirstSignalKeys lists the observed quota headers that carry a window
// reset time in unix seconds, most authoritative first. The weekly window
// decides which subscription would forfeit quota soonest.
var resetFirstSignalKeys = []string{
	"anthropic-ratelimit-unified-7d-reset",
	"anthropic-ratelimit-unified-reset",
}

// quotaReserveMetadataKey names the auth file field holding the percentage of
// quota the hub must leave unused, for a subscription shared with a person
// who uses it directly.
const quotaReserveMetadataKey = "quota_reserve_percent"
const fiveHourReserveKey = "quota_reserve_5h_percent"
const fiveHourReserveObservationKey = "quota_reserve_5h_observation"

var quotaReserveWindows = []struct {
	utilizationKey string
	reserveKey     string
	resetKey       string
	allowPinned    bool
}{
	{
		utilizationKey: "anthropic-ratelimit-unified-5h-utilization",
		reserveKey:     fiveHourReserveKey,
		resetKey:       "anthropic-ratelimit-unified-5h-reset",
	},
	{
		utilizationKey: "anthropic-ratelimit-unified-7d-utilization",
		reserveKey:     "quota_reserve_7d_percent",
		allowPinned:    true,
	},
}

// ResetFirstSelector spends the available credential whose quota window resets
// soonest, because quota left unused at reset is lost. Credentials without a
// current reset observation are picked first so their window gets observed.
// Exhausted credentials are already excluded by cooldown, so the next one is
// used once the soonest-resetting credential runs out.
type ResetFirstSelector struct{}

// Pick selects the available auth with the earliest observed quota reset.
func (s *ResetFirstSelector) Pick(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, auths []*Auth) (*Auth, error) {
	_ = opts
	now := time.Now()
	available, err := getSelectorAvailableAuths(ctx, auths, provider, model, now)
	if err != nil {
		return nil, err
	}
	available = preferCodexWebsocketAuths(ctx, provider, available)
	best := available[0]
	bestReset, bestKnown := observedQuotaResetAt(best, now)
	for _, candidate := range available[1:] {
		reset, known := observedQuotaResetAt(candidate, now)
		if !bestKnown {
			break
		}
		if !known || reset.Before(bestReset) {
			best, bestReset, bestKnown = candidate, reset, known
		}
	}
	return best, nil
}

// observedQuotaResetAt returns the credential's next quota reset. A reset in
// the past is stale: the window rolled over and must be observed again.
func observedQuotaResetAt(auth *Auth, now time.Time) (time.Time, bool) {
	if auth == nil || len(auth.Quota.Signals) == 0 {
		return time.Time{}, false
	}
	for _, key := range resetFirstSignalKeys {
		for name, value := range auth.Quota.Signals {
			if !strings.EqualFold(name, key) {
				continue
			}
			seconds, errParse := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
			if errParse != nil || seconds <= 0 {
				continue
			}
			reset := time.Unix(seconds, 0)
			if !reset.After(now) {
				return time.Time{}, false
			}
			return reset, true
		}
	}
	return time.Time{}, false
}

type quotaReserveRouteKey struct{}

// withQuotaReserveRoute keeps the requested model visible to the reserve check,
// which only sees the prefix-stripped model.
func withQuotaReserveRoute(ctx context.Context, routeModel string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, quotaReserveRouteKey{}, routeModel)
}

// quotaReserveReached uses the last provider observation for each protected window.
// Explicit account selection can bypass the weekly reserve.
func quotaReserveReached(ctx context.Context, auth *Auth, now time.Time) bool {
	if auth == nil {
		return false
	}
	pinned := false
	if prefix := strings.TrimSpace(auth.Prefix); prefix != "" && ctx != nil {
		route, _ := ctx.Value(quotaReserveRouteKey{}).(string)
		pinned = strings.HasPrefix(strings.TrimSpace(route), prefix+"/")
	}
	for _, window := range quotaReserveWindows {
		if pinned && window.allowPinned {
			continue
		}
		reserve, ok := quotaReservePercent(auth, window.reserveKey)
		if !ok {
			reserve, ok = quotaReservePercent(auth, quotaReserveMetadataKey)
		}
		if !ok {
			continue
		}
		limit := (100 - reserve) / 100
		if window.reserveKey == fiveHourReserveKey {
			saved, _ := auth.Metadata[fiveHourReserveObservationKey].(map[string]any)
			usage, _ := saved["utilization"].(string)
			expiry, _ := saved["reset"].(string)
			if used, errParse := strconv.ParseFloat(usage, 64); errParse == nil && used >= limit {
				if reset, errParse := strconv.ParseInt(expiry, 10, 64); errParse == nil && reset > now.Unix() {
					return true
				}
			}
		}
		used, reset := observedQuotaWindow(auth.Quota, window.utilizationKey, window.resetKey)
		if used >= limit && (reset == 0 || reset > now.Unix()) {
			return true
		}
	}
	return false
}

func observedQuotaWindow(quota QuotaState, utilizationKey, resetKey string) (float64, int64) {
	var used float64
	var reset int64
	for name, value := range quota.Signals {
		switch {
		case strings.EqualFold(name, utilizationKey):
			if utilization, errParse := strconv.ParseFloat(strings.TrimSpace(value), 64); errParse == nil {
				used = utilization
			}
		case resetKey != "" && strings.EqualFold(name, resetKey):
			if seconds, errParse := strconv.ParseInt(strings.TrimSpace(value), 10, 64); errParse == nil && seconds > 0 {
				reset = seconds
			}
		}
	}
	if resetKey != "" && reset == 0 && !quota.ObservedAt.IsZero() {
		reset = quota.ObservedAt.Add(5 * time.Hour).Unix()
	}
	return used, reset
}

// Persist the short-window watermark if the hub restarts or a later response omits it.
func rememberFiveHourQuotaReserve(auth *Auth, now time.Time) {
	reserve, ok := quotaReservePercent(auth, fiveHourReserveKey)
	if !ok {
		return
	}
	used, reset := observedQuotaWindow(auth.Quota, "anthropic-ratelimit-unified-5h-utilization", "anthropic-ratelimit-unified-5h-reset")
	if !(used >= (100-reserve)/100) || reset <= now.Unix() {
		return
	}
	saved, _ := auth.Metadata[fiveHourReserveObservationKey].(map[string]any)
	expiry := strconv.FormatInt(reset, 10)
	if saved["reset"] == expiry {
		savedUsage, _ := saved["utilization"].(string)
		if previous, errParse := strconv.ParseFloat(savedUsage, 64); errParse == nil && previous >= used {
			return
		}
	}
	auth.Metadata[fiveHourReserveObservationKey] = map[string]any{
		"utilization": strconv.FormatFloat(used, 'f', -1, 64),
		"reset":       expiry,
	}
}

func quotaReservePercent(auth *Auth, key string) (float64, bool) {
	if auth == nil || auth.Metadata == nil {
		return 0, false
	}
	var reserve float64
	switch value := auth.Metadata[key].(type) {
	case float64:
		reserve = value
	case int:
		reserve = float64(value)
	case json.Number:
		parsed, errParse := value.Float64()
		if errParse != nil {
			return 0, false
		}
		reserve = parsed
	case string:
		parsed, errParse := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if errParse != nil {
			return 0, false
		}
		reserve = parsed
	default:
		return 0, false
	}
	if !(reserve > 0 && reserve < 100) {
		return 0, false
	}
	return reserve, true
}
