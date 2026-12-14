package proxy

import (
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Muriel-Gasparini/antigravity-account-switcher/internal/config"
)

// The user's current policy: carbon may drop to neon or Opus but no lower, neon to hydrogen then Sonnet,
// hydrogen to Sonnet, and nothing ever falls through to Flash.
var userChainRules = []config.FallbackRule{
	{Match: "hydrogen", Target: "claude-sonnet-5-5-high"},
	{Match: "neon", Target: "gemini-4-hydrogen-high", Then: []string{"claude-sonnet-5-5-high"}, PaidOnly: true},
	{Match: "carbon", Target: "gemini-4-neon-high", Then: []string{"claude-opus-5-5-high", "claude-sonnet-5-5-high"}, PaidOnly: true},
}

func TestE2E_CarbonFallbackStaysOnCarbonChain(t *testing.T) {
	env := newRoutedEnv(t, func(token, path string) (int, string) {
		if strings.Contains(path, "carbon") || strings.Contains(path, "neon") {
			return 429, quotaBody
		}
		return 200, ""
	}, standardAccounts(), WithFallbackRules(userChainRules), WithContinueWith(nil), WithForcePrimary(false))

	if code := gen(t, env.server.URL, "gemini-4-carbon-high"); code != 200 {
		t.Fatalf("carbon should finish on Opus, got %d", code)
	}
	calls := env.upstream.snapshot()
	if last := calls[len(calls)-1]; !strings.Contains(last.Path, "claude-opus-5-5-high") {
		t.Fatalf("after neon failed, carbon must continue to Opus (its own chain), got %+v", calls)
	}
	for _, c := range calls {
		if strings.Contains(c.Path, "hydrogen") || strings.Contains(c.Path, "flash") || strings.Contains(c.Path, "sonnet") {
			t.Fatalf("carbon fell below neon/Opus: %+v", calls)
		}
	}
}

func TestE2E_CarbonChainExhaustedReturns429(t *testing.T) {
	env := newRoutedEnv(t, func(token, path string) (int, string) {
		if strings.Contains(path, "carbon") || strings.Contains(path, "neon") || strings.Contains(path, "claude-opus") {
			return 429, quotaBody
		}
		return 200, ""
	}, standardAccounts(), WithFallbackRules(userChainRules), WithContinueWith(nil), WithForcePrimary(false))

	if code := gen(t, env.server.URL, "gemini-4-carbon-high"); code != 429 {
		t.Fatalf("with carbon, neon and Opus out the pool must report 429, got %d", code)
	}
	for _, c := range env.upstream.snapshot() {
		if strings.Contains(c.Path, "hydrogen") || strings.Contains(c.Path, "flash") || strings.Contains(c.Path, "sonnet") {
			t.Fatalf("carbon fell below neon/Opus: %+v", c)
		}
	}
}

func TestE2E_NeonFallsToHydrogenThenSonnet(t *testing.T) {
	env := newRoutedEnv(t, func(token, path string) (int, string) {
		if strings.Contains(path, "gemini-") {
			return 429, quotaBody // Gemini quota gone everywhere
		}
		return 200, ""
	}, standardAccounts(), WithFallbackRules(userChainRules), WithContinueWith(nil), WithForcePrimary(false))

	if code := gen(t, env.server.URL, "gemini-4-neon-high"); code != 200 {
		t.Fatalf("neon should finish on Sonnet, got %d: %+v", code, env.upstream.snapshot())
	}
	calls := env.upstream.snapshot()
	if last := calls[len(calls)-1]; !strings.Contains(last.Path, "claude-sonnet-5-5-high") {
		t.Fatalf("expected Sonnet last, got %+v", calls)
	}
}

// A rewritten request (carbon -> Opus) that hits NOT_FOUND blocks only that model on the account, not the whole
// Claude family: the next Claude target (Sonnet) is still tried on the same account.
func TestE2E_RewrittenNotFoundBlocksOnlyThatModel(t *testing.T) {
	env := newRoutedEnv(t, func(token, path string) (int, string) {
		if strings.Contains(path, "claude-opus") {
			return 404, `{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}}`
		}
		if strings.Contains(path, "claude-sonnet") {
			return 200, ""
		}
		return 429, quotaBody
	}, standardAccounts(), WithFallbackRules(userChainRules), WithContinueWith(nil), WithForcePrimary(false))

	if code, body := genBody(t, env.server.URL, "gemini-4-carbon-high"); code != 200 {
		t.Fatalf("expected Sonnet to serve after Opus NOT_FOUND, got %d %s", code, body)
	}
	var opusOnU, sonnetOnU bool
	for _, c := range env.upstream.snapshot() {
		opusOnU = opusOnU || (c.Token == "heavy-u" && strings.Contains(c.Path, "claude-opus"))
		sonnetOnU = sonnetOnU || (c.Token == "heavy-u" && strings.Contains(c.Path, "claude-sonnet"))
	}
	if !opusOnU || !sonnetOnU {
		t.Fatalf("Opus NOT_FOUND on u must not block Sonnet on u; calls %+v", env.upstream.snapshot())
	}
}

type attempt struct{ model, token string }

func attempts(calls []upstreamCall) []attempt {
	out := make([]attempt, 0, len(calls))
	for _, c := range calls {
		m := strings.TrimPrefix(c.Path, "/v1internal/models/")
		if i := strings.Index(m, ":"); i >= 0 {
			m = m[:i]
		}
		out = append(out, attempt{m, c.Token})
	}
	return out
}

// Carbon must try neon on every paid account before moving to Opus: neon is out on u but serves on h1.
func TestE2E_CarbonTriesNeonOnEveryAccountBeforeOpus(t *testing.T) {
	env := newRoutedEnv(t, func(token, path string) (int, string) {
		if strings.Contains(path, "carbon") || (strings.Contains(path, "neon") && token == "heavy-u") {
			return 429, quotaBody
		}
		return 200, ""
	}, standardAccounts(), WithFallbackRules(userChainRules), WithContinueWith(nil), WithForcePrimary(false))

	if code := gen(t, env.server.URL, "gemini-4-carbon-high"); code != 200 {
		t.Fatalf("expected neon on h1 to serve, got %d", code)
	}
	want := []attempt{
		{"gemini-4-carbon-high", "heavy-u"}, {"gemini-4-carbon-high", "heavy-1"},
		{"gemini-4-neon-high", "heavy-u"}, {"gemini-4-neon-high", "heavy-1"},
	}
	if got := attempts(env.upstream.snapshot()); !reflect.DeepEqual(got, want) {
		t.Fatalf("attempt order\n got %+v\nwant %+v", got, want)
	}
}

// Neon goes neon (all paid accounts) -> hydrogen (all accounts) -> Sonnet, in that order.
func TestE2E_NeonChainOrder(t *testing.T) {
	env := newRoutedEnv(t, func(token, path string) (int, string) {
		if strings.Contains(path, "gemini-") {
			return 429, quotaBody
		}
		return 200, ""
	}, standardAccounts(), WithFallbackRules(userChainRules), WithContinueWith(nil), WithForcePrimary(false))

	if code := gen(t, env.server.URL, "gemini-4-neon-high"); code != 200 {
		t.Fatalf("neon should finish on Sonnet, got %d", code)
	}
	got := attempts(env.upstream.snapshot())
	stage := func(m string) int {
		switch {
		case strings.Contains(m, "neon"):
			return 0
		case strings.Contains(m, "hydrogen"):
			return 1
		case strings.Contains(m, "sonnet"):
			return 2
		}
		return 9
	}
	seen := map[string]bool{}
	for i, a := range got {
		if stage(a.model) == 9 || (i > 0 && stage(a.model) < stage(got[i-1].model)) {
			t.Fatalf("chain went out of order: %+v", got)
		}
		seen[a.model] = true
	}
	if !seen["gemini-4-neon-high"] || !seen["gemini-4-hydrogen-high"] || got[len(got)-1].model != "claude-sonnet-5-5-high" {
		t.Fatalf("neon must try neon, then hydrogen, then end on Sonnet: %+v", got)
	}
}

// A configured force_primary rewrite is not a fallback: no swap notice. A real fallback after the rewrite is
// reported from the forced primary, not from the model the client named.
func TestE2E_SwapHookIgnoresForcePrimaryRewrite(t *testing.T) {
	var mu sync.Mutex
	var swaps []string
	hook := WithModelSwapHook(func(req, served string) {
		mu.Lock()
		swaps = append(swaps, req+">"+served)
		mu.Unlock()
	})
	var hydrogenOut atomic.Bool
	env := newRoutedEnvWith(t, func(token, path string) (int, string) {
		if hydrogenOut.Load() && strings.Contains(path, "hydrogen") {
			return 429, quotaBody
		}
		return 200, ""
	}, standardAccounts(), []Option{hook},
		WithModelFallback("gemini-4-hydrogen-high", "claude-sonnet-5-5-high", true), WithForcePrimary(true),
		WithFallbackRules([]config.FallbackRule{{Match: "hydrogen", Target: "claude-sonnet-5-5-high"}}), WithContinueWith(nil))

	if code := gen(t, env.server.URL, "gemini-4-neon-high"); code != 200 {
		t.Fatalf("forced primary should serve, got %d", code)
	}
	mu.Lock()
	if len(swaps) != 0 {
		t.Fatalf("force_primary rewrite must not be reported as a fallback, got %v", swaps)
	}
	mu.Unlock()

	hydrogenOut.Store(true)
	if code := gen(t, env.server.URL, "gemini-4-neon-high"); code != 200 {
		t.Fatalf("Sonnet fallback should serve, got %d; calls %+v", code, env.upstream.snapshot())
	}
	// The hook runs after the answer is written: give it a moment.
	for i := 0; i < 100; i++ {
		mu.Lock()
		n := len(swaps)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(swaps) != 1 || swaps[0] != "gemini-4-hydrogen-high>claude-sonnet-5-5-high" {
		t.Fatalf("expected one swap notice from the forced primary, got %v; calls %+v", swaps, env.upstream.snapshot())
	}
}
