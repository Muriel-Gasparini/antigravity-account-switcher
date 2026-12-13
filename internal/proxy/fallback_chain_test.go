package proxy

import (
	"strings"
	"testing"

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
