package proxy

import (
	"strings"

	"github.com/Muriel-Gasparini/antigravity-account-switcher/internal/config"
)

// fallbackRule is the pre-computed form of config.FallbackRule.
type fallbackRule struct {
	matchLower string
	target     string // first target (kept for compatibility)
	targetCat  ModelCategory
	targets    []string // full chain: target, then each "then" entry, in order
	paidOnly   bool
}

// WithFallbackRules configures per-model-family fallback targets (see config.FallbackRule).
// A rule fires only after the requested model could not be served by ANY account in the pool.
func WithFallbackRules(rules []config.FallbackRule) FailoverOption {
	return func(f *FailoverEngine) {
		f.rules = compileFallbackRules(rules)
		f.paidOnlyKeys.Store(paidOnlyKeySet(f.rules))
		f.ruleKeys.Store(ruleKeyList(f.rules))
	}
}

func ruleKeyList(rules []fallbackRule) []string {
	out := make([]string, 0, len(rules))
	for _, r := range rules {
		out = append(out, r.matchLower)
	}
	return out
}

// rulesSnapshot returns the rule match tokens without taking f.mu.
func (f *FailoverEngine) rulesSnapshot() []string {
	keys, _ := f.ruleKeys.Load().([]string)
	return keys
}

// paidOnlyKeySet lists the route keys of paid-only rules. Stored atomically so eligibility checks can
// read it whether or not the caller holds f.mu.
func paidOnlyKeySet(rules []fallbackRule) map[string]bool {
	m := make(map[string]bool)
	for _, r := range rules {
		if r.paidOnly {
			m[r.matchLower] = true
		}
	}
	return m
}

func (f *FailoverEngine) isPaidOnlyKey(key string) bool {
	if key == "" {
		return false
	}
	m, _ := f.paidOnlyKeys.Load().(map[string]bool)
	return m[key]
}

// WithForcePrimary controls whether handlers rewrite every request to the configured primary model.
func WithForcePrimary(enabled bool) FailoverOption {
	return func(f *FailoverEngine) {
		f.forcePrimaryDisabled = !enabled
	}
}

func compileFallbackRules(rules []config.FallbackRule) []fallbackRule {
	out := make([]fallbackRule, 0, len(rules))
	for _, r := range rules {
		m := strings.ToLower(strings.TrimSpace(r.Match))
		t := strings.TrimSpace(r.Target)
		if m == "" || t == "" {
			continue
		}
		chain := []string{t}
		for _, n := range r.Then {
			if n = strings.TrimSpace(n); n != "" && !strings.Contains(strings.ToLower(n), m) {
				chain = append(chain, n)
			}
		}
		out = append(out, fallbackRule{matchLower: m, target: t, targetCat: CategorizeModel(t), targets: chain, paidOnly: r.PaidOnly})
	}
	return out
}

// SetFallbackRules hot-swaps the rule set.
func (f *FailoverEngine) SetFallbackRules(rules []config.FallbackRule) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rules = compileFallbackRules(rules)
	f.paidOnlyKeys.Store(paidOnlyKeySet(f.rules))
	f.ruleKeys.Store(ruleKeyList(f.rules))
}

// ruleForLocked returns the first rule whose match is contained in the model ID.
func (f *FailoverEngine) ruleForLocked(model string) *fallbackRule {
	if len(f.rules) == 0 {
		return nil
	}
	lower := strings.ToLower(NormalizeModelName(model))
	if lower == "" {
		return nil
	}
	for i := range f.rules {
		if strings.Contains(lower, f.rules[i].matchLower) {
			return &f.rules[i]
		}
	}
	return nil
}

// shouldForcePrimary reports whether the handler may rewrite this request to the primary model.
// A model covered by a fallback rule is never rewritten: the user's explicit choice drives the rule.
func (f *FailoverEngine) shouldForcePrimary(model string) bool {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.forcePrimaryDisabled {
		return false
	}
	return f.ruleForLocked(model) == nil
}
