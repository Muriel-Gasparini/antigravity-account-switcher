package proxy

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ExhaustionInfo describes one failed upstream attempt in enough detail to size the hold that keeps the
// account out of rotation for the failed model.
type ExhaustionInfo struct {
	Kind ExhaustionKind
	// ResetAfter is the reset / retry delay reported by the upstream response (0 = not reported).
	ResetAfter time.Duration
	// WeakSignal marks a 404 whose body did not carry a recognisable "model not found" marker: the
	// account is still rotated away from, but only held for unavailableWeakHold.
	WeakSignal bool
}

const (
	// quotaHoldDefault is how long a 429 without any reset information keeps an account out for a model.
	quotaHoldDefault = 5 * time.Minute
	// holdResponseMin is the smallest hold derived from a reset delay reported by the upstream response.
	holdResponseMin = 10 * time.Second
	// unavailableWeakHold is the 404 hold when the body did not clearly say "model not found".
	unavailableWeakHold = 5 * time.Minute
)

var (
	// "retryDelay":"34.5s" (google.rpc.RetryInfo) and "quotaResetDelay":"1h2m3.5s" (ErrorInfo metadata).
	reDelayKey = regexp.MustCompile(`(?i)"(?:retryDelay|quotaResetDelay)"\s*:\s*"([^"]+)"`)
	// "quotaResetTimeStamp":"2026-12-03T14:55:34Z"
	reResetStamp = regexp.MustCompile(`(?i)"(?:quotaResetTimeStamp|quotaResetTimestamp|resetTime)"\s*:\s*"([^"]+)"`)
	// Free text: "Your quota will reset after 2h30m5s." / "Please retry in 34.5s" / "refresh in 2 hours, 27 minutes".
	// A part is a number followed by a run of letters: "1h2m3.5s" splits at each digit, "2 hours, 27 minutes"
	// at the spaces. The letters are checked against known units in parseLooseDuration.
	reDelayText = regexp.MustCompile(`(?i)(?:reset after|retry in|retry after|refresh in|reset in)\s+((?:\d+(?:\.\d+)?\s*[a-z]+[\s,]*(?:and\s+)?)+)`)
	reDurPart   = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*([a-z]+)`)
)

// parseLooseDuration understands "34.5s", "1h2m3.5s" and "2 hours, 27 minutes".
func parseLooseDuration(s string) time.Duration {
	var total time.Duration
	found := false
	for _, m := range reDurPart.FindAllStringSubmatch(s, -1) {
		v, err := strconv.ParseFloat(m[1], 64)
		if err != nil || v < 0 {
			continue
		}
		var unit time.Duration
		switch strings.ToLower(m[2]) {
		case "ms":
			unit = time.Millisecond
		case "h", "hr", "hrs", "hour", "hours":
			unit = time.Hour
		case "m", "min", "mins", "minute", "minutes":
			unit = time.Minute
		case "s", "sec", "secs", "second", "seconds":
			unit = time.Second
		default:
			continue // not a duration unit ("5 more", "3 accounts")
		}
		total += time.Duration(v * float64(unit))
		found = true
	}
	if !found {
		return 0
	}
	return total
}

// ParseResetAfter extracts how long an exhausted quota / unavailable model is expected to stay that way
// from an upstream error response: the Retry-After header, google.rpc RetryInfo / ErrorInfo fields, a
// reset timestamp, or a "reset after 2h30m" style message. It returns 0 when nothing usable is present.
func ParseResetAfter(h http.Header, body []byte) time.Duration {
	if h != nil {
		if ra := strings.TrimSpace(h.Get("Retry-After")); ra != "" {
			if secs, err := strconv.ParseFloat(ra, 64); err == nil && secs > 0 {
				return time.Duration(secs * float64(time.Second))
			}
			if t, err := http.ParseTime(ra); err == nil {
				if d := time.Until(t); d > 0 {
					return d
				}
			}
		}
	}
	if len(body) == 0 {
		return 0
	}
	text := string(body)
	var best time.Duration
	consider := func(d time.Duration) {
		if d > 0 && (best == 0 || d > best) {
			best = d
		}
	}
	for _, m := range reDelayKey.FindAllStringSubmatch(text, -1) {
		consider(parseLooseDuration(m[1]))
	}
	for _, m := range reResetStamp.FindAllStringSubmatch(text, -1) {
		if t, err := time.Parse(time.RFC3339, strings.TrimSpace(m[1])); err == nil {
			consider(time.Until(t))
		}
	}
	if best == 0 {
		for _, m := range reDelayText.FindAllStringSubmatch(text, -1) {
			consider(parseLooseDuration(m[1]))
		}
	}
	return best
}

// isGenerationPath reports whether a request path is a content generation call (the only calls for which a
// 404 means "this account cannot use that model").
func isGenerationPath(path string) bool {
	return strings.Contains(path, "generateContent") || strings.Contains(path, "GenerateContent")
}

var notFoundMarkers = []string{"not_found", "not found", "not supported", "is not available", "no longer available", "does not exist", "unknown model", "entity"}

// ClassifyModelNotFound decides whether a 404 on a generation request means "this account is not entitled to
// the model" and the request should rotate to another account. Every 404 on a generation path rotates (the
// literal Google status token NOT_FOUND is not guaranteed to be present); weak is true when the body carries
// none of the recognised markers, which shortens the resulting hold.
func ClassifyModelNotFound(path string, status int, body []byte) (rotate, weak bool) {
	if status != http.StatusNotFound || !isGenerationPath(path) {
		return false, false
	}
	lower := strings.ToLower(string(body))
	for _, m := range notFoundMarkers {
		if strings.Contains(lower, m) {
			return true, false
		}
	}
	return true, true
}
