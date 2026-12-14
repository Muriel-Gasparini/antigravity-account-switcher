package proxy

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Muriel-Gasparini/antigravity-account-switcher/internal/domain"
)

const (
	// modelAvailTTL is how long a successful entitlement lookup is considered fresh.
	modelAvailTTL = 10 * time.Minute
	// modelAvailErrTTL throttles retries after a failed lookup (the guard fails open meanwhile).
	modelAvailErrTTL = 2 * time.Minute
	// modelAvailPrefetchConcurrency bounds parallel entitlement lookups across the pool.
	modelAvailPrefetchConcurrency = 8
	// modelAvailPrefetchTimeout bounds how long a failover decision may wait on lookups.
	modelAvailPrefetchTimeout = 4 * time.Second
)

// ModelLister returns the models a Google account is entitled to use, given a Bearer access token.
// In production this is quota.FetchAvailableModelsFromCloudCode.
type ModelLister func(ctx context.Context, accessToken string) ([]*domain.ModelInfo, error)

// WithModelAvailability enables entitlement-aware failover. When configured, the engine will not
// fall back to (or rotate onto) an account for a model family that account cannot actually serve.
// Example: consumer accounts only expose "claude-*-disabled" models, so Claude fallback must skip them.
func WithModelAvailability(lister ModelLister) FailoverOption {
	return func(f *FailoverEngine) {
		f.modelLister = lister
	}
}

// modelAvailEntry records which model categories an account has at least one enabled model for.
type modelAvailEntry struct {
	known   bool
	enabled map[ModelCategory]bool
	ids     map[string]bool // lower-cased IDs of enabled models
	expires time.Time
	// geminiOutUntil: for each listed Gemini model, until when the account reported 0% quota for it (zero when
	// it has quota). Claude figures in the model list are not reliable and are ignored.
	geminiOutUntil map[string]time.Time
}

// isModelDisabled reports whether an upstream model ID is a placeholder for a feature
// the account is not entitled to (e.g. "claude-sonnet-5-5-disabled").
func isModelDisabled(id string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(id)), "-disabled")
}

func buildModelAvailEntry(models []*domain.ModelInfo, now time.Time) *modelAvailEntry {
	entry := &modelAvailEntry{enabled: make(map[ModelCategory]bool), ids: make(map[string]bool), geminiOutUntil: make(map[string]time.Time)}
	if len(models) == 0 {
		// An empty listing carries no information: fail open.
		entry.expires = now.Add(modelAvailErrTTL)
		return entry
	}
	entry.known = true
	entry.expires = now.Add(modelAvailTTL)
	for _, m := range models {
		if m == nil || m.Disabled || isModelDisabled(m.ID) {
			continue
		}
		if CategorizeModel(m.ID) == CategoryGemini {
			entry.geminiOutUntil[strings.ToLower(NormalizeModelName(m.ID))] = m.QuotaExhaustedUntil
		}
		entry.ids[strings.ToLower(NormalizeModelName(m.ID))] = true
		if cat := CategorizeModel(m.ID); cat != CategoryUnknown {
			entry.enabled[cat] = true
		}
	}
	return entry
}

func (f *FailoverEngine) modelAvailFresh(accountID string, now time.Time) bool {
	f.availMu.Lock()
	defer f.availMu.Unlock()
	e := f.modelAvail[accountID]
	return e != nil && now.Before(e.expires)
}

func (f *FailoverEngine) storeModelAvail(accountID string, e *modelAvailEntry) {
	f.availMu.Lock()
	defer f.availMu.Unlock()
	if f.modelAvail == nil {
		f.modelAvail = make(map[string]*modelAvailEntry)
	}
	// Keep a previously known entitlement if a refresh attempt failed.
	if old := f.modelAvail[accountID]; old != nil && old.known && !e.known {
		old.expires = e.expires
		return
	}
	f.modelAvail[accountID] = e
}

// ensureModelAvailability refreshes the entitlement cache for one account if it is stale.
// It performs network I/O and must be called without holding f.mu.
func (f *FailoverEngine) ensureModelAvailability(ctx context.Context, acc *domain.Account) {
	if f == nil || f.modelLister == nil || acc == nil || acc.AccessToken == "" {
		return
	}
	now := time.Now()
	if f.modelAvailFresh(acc.ID, now) {
		return
	}
	models, err := f.modelLister(ctx, acc.AccessToken)
	if err != nil {
		f.storeModelAvail(acc.ID, &modelAvailEntry{expires: now.Add(modelAvailErrTTL)})
		return
	}
	f.storeModelAvail(acc.ID, buildModelAvailEntry(models, now))
}

// ensureModelAvailabilityAsync refreshes the cache in the background (deduplicated per account).
// Used on the predictive hot path, which must never block on the network.
func (f *FailoverEngine) ensureModelAvailabilityAsync(acc *domain.Account) {
	if f == nil || f.modelLister == nil || acc == nil || acc.AccessToken == "" {
		return
	}
	if f.modelAvailFresh(acc.ID, time.Now()) {
		return
	}
	f.availMu.Lock()
	if f.availInflight == nil {
		f.availInflight = make(map[string]struct{})
	}
	if _, busy := f.availInflight[acc.ID]; busy {
		f.availMu.Unlock()
		return
	}
	f.availInflight[acc.ID] = struct{}{}
	f.availMu.Unlock()

	snapshot := *acc
	go func() {
		defer func() {
			f.availMu.Lock()
			delete(f.availInflight, snapshot.ID)
			f.availMu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), modelAvailPrefetchTimeout)
		defer cancel()
		f.ensureModelAvailability(ctx, &snapshot)
	}()
}

// prefetchPoolAvailability warms the entitlement cache for every available account so that a
// rotation decision (made under f.mu) can be answered from memory. Cheap when the cache is warm.
func (f *FailoverEngine) prefetchPoolAvailability(ctx context.Context) {
	if f == nil || f.modelLister == nil || f.accountRepo == nil {
		return
	}
	accounts, err := f.listAccounts(ctx)
	if err != nil {
		return
	}
	now := time.Now()
	var stale []*domain.Account
	for _, a := range accounts {
		if a != nil && a.IsAvailable() && !f.modelAvailFresh(a.ID, now) {
			stale = append(stale, a)
		}
	}
	if len(stale) == 0 {
		return
	}

	pCtx, cancel := context.WithTimeout(ctx, modelAvailPrefetchTimeout)
	defer cancel()

	sem := make(chan struct{}, modelAvailPrefetchConcurrency)
	var wg sync.WaitGroup
	for _, a := range stale {
		wg.Add(1)
		sem <- struct{}{}
		go func(acc *domain.Account) {
			defer wg.Done()
			defer func() { <-sem }()
			f.ensureModelAvailability(pCtx, acc)
		}(a)
	}
	wg.Wait()
}

// accountServesCategory reports whether the account can serve at least one model of the category.
// Unknown categories and accounts with no (or failed) entitlement data fail open.
// Safe to call while holding f.mu (uses only availMu).
func (f *FailoverEngine) accountServesCategory(accountID string, cat ModelCategory) bool {
	if f == nil || f.modelLister == nil || cat == CategoryUnknown {
		return true
	}
	f.availMu.Lock()
	defer f.availMu.Unlock()
	e := f.modelAvail[accountID]
	if e == nil || !e.known {
		return true
	}
	return e.enabled[cat]
}

// nextAvailableForModelLocked picks the next 'active' account (least recently updated first) that
// is entitled to serve the failed model's family. Without entitlement support, or for an unknown
// model, it defers to the repository's plain LRU selection.
func (f *FailoverEngine) nextAvailableForModelLocked(ctx context.Context, excludeID, model string) (*domain.Account, error) {
	cat := CategorizeModel(model)
	if f.modelLister == nil || cat == CategoryUnknown {
		return f.accountRepo.GetNextAvailable(ctx, excludeID)
	}
	accounts, err := f.listAccounts(ctx)
	if err != nil {
		return f.accountRepo.GetNextAvailable(ctx, excludeID)
	}
	var best *domain.Account
	for _, a := range accounts {
		if a == nil || a.ID == excludeID || !a.IsAvailable() || !f.accountServesCategory(a.ID, cat) {
			continue
		}
		if best == nil || a.UpdatedAt.Before(best.UpdatedAt) {
			best = a
		}
	}
	if best == nil {
		return nil, domain.ErrNoAvailableAccount
	}
	return best, nil
}

// accountServesModel reports whether the account may use the exact model. It fails open
// (returns true) when entitlements are not tracked or not yet known for the account.
func (f *FailoverEngine) accountServesModel(accountID, model string) bool {
	if f == nil || f.modelLister == nil {
		return true
	}
	f.availMu.Lock()
	defer f.availMu.Unlock()
	e := f.modelAvail[accountID]
	if e == nil || !e.known {
		return true
	}
	return e.ids[strings.ToLower(NormalizeModelName(model))]
}

// accountKnownToServeModel is the strict variant used when *borrowing* an account for a fallback:
// the account must be positively known to offer the model.
func (f *FailoverEngine) accountKnownToServeModel(accountID, model string) bool {
	if f == nil {
		return false
	}
	if f.modelLister == nil {
		return true
	}
	f.availMu.Lock()
	defer f.availMu.Unlock()
	e := f.modelAvail[accountID]
	return e != nil && e.known && e.ids[strings.ToLower(NormalizeModelName(model))]
}

// geminiQuotaOut reports whether Google's own model list says the account has no quota for the Gemini model
// (route key) right now. A listed model uses its own figure. A model the list does not show (premium models
// are often missing) counts as out only when every listed Gemini model is out, i.e. the account's shared
// Gemini quota is gone; one exhausted model must not block the others.
func (f *FailoverEngine) geminiQuotaOut(accountID, modelK string) bool {
	if f == nil || f.modelLister == nil {
		return false
	}
	f.availMu.Lock()
	defer f.availMu.Unlock()
	e := f.modelAvail[accountID]
	if e == nil || !e.known || len(e.geminiOutUntil) == 0 {
		return false
	}
	now := time.Now()
	key := strings.ToLower(NormalizeModelName(modelK))
	// An exact model ID decides on its own; substring matching is only for rule keys like "hydrogen".
	if until, ok := e.geminiOutUntil[key]; ok && key != "" {
		return now.Before(until)
	}
	matched, out := 0, 0
	for id, until := range e.geminiOutUntil {
		if key != "" && (id == key || strings.Contains(id, key)) {
			matched++
			if now.Before(until) {
				out++
			}
		}
	}
	if matched > 0 {
		return out == matched
	}
	for _, until := range e.geminiOutUntil {
		if !now.Before(until) {
			return false
		}
	}
	return true
}

// knownFreeAccount reports whether the account is known to be a free account: its model list is known
// and has no enabled Claude model. Unknown accounts are not treated as free (fail open).
func (f *FailoverEngine) knownFreeAccount(accountID string) bool {
	if f == nil || f.modelLister == nil {
		return false
	}
	f.availMu.Lock()
	defer f.availMu.Unlock()
	e := f.modelAvail[accountID]
	return e != nil && e.known && !e.enabled[CategoryClaudeGPT]
}

// splitModelID splits "claude-opus-5-5-medium" into base "claude-opus", version [5 5] and suffix "medium".
func splitModelID(id string) (base string, version []int, suffix string) {
	parts := strings.Split(strings.ToLower(NormalizeModelName(id)), "-")
	i := 0
	var b []string
	for ; i < len(parts); i++ {
		if _, err := strconv.Atoi(parts[i]); err == nil {
			break
		}
		b = append(b, parts[i])
	}
	for ; i < len(parts); i++ {
		n, err := strconv.Atoi(parts[i])
		if err != nil {
			break
		}
		version = append(version, n)
	}
	return strings.Join(b, "-"), version, strings.Join(parts[i:], "-")
}

func newerVersion(a, b []int) bool {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return len(a) > len(b)
}

// resolveModelID keeps fallback targets working across model renames: if no account offers the configured
// ID (e.g. "claude-opus-5-5-medium") but accounts offer a model of the same line and thinking level
// (e.g. "claude-opus-5-6-medium"), the newest such model is used instead. Unknown data leaves id unchanged.
func (f *FailoverEngine) resolveModelID(id string) string {
	if f == nil || f.modelLister == nil {
		return id
	}
	want := strings.ToLower(NormalizeModelName(id))
	base, _, suffix := splitModelID(want)
	if base == "" {
		return id
	}
	f.availMu.Lock()
	defer f.availMu.Unlock()
	best, bestVer, anyKnown := "", []int(nil), false
	for _, e := range f.modelAvail {
		if e == nil || !e.known {
			continue
		}
		anyKnown = true
		if e.ids[want] {
			return id
		}
		for cand := range e.ids {
			cb, cv, cs := splitModelID(cand)
			if cb == base && cs == suffix && len(cv) > 0 && (best == "" || newerVersion(cv, bestVer)) {
				best, bestVer = cand, cv
			}
		}
	}
	if !anyKnown || best == "" {
		return id
	}
	return best
}
