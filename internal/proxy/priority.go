package proxy

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/Muriel-Gasparini/antigravity-account-switcher/internal/domain"
)

const (
	bucketSnapTTL = 20 * time.Second
	holdDefault   = 10 * time.Minute
	holdMin       = time.Minute
	holdMax       = 30 * time.Minute
	capacityHold  = 3 * time.Minute
)

// ExhaustionKind distinguishes why an upstream attempt failed.
type ExhaustionKind int

const (
	// KindQuota is a 429 / RESOURCE_EXHAUSTED: the account's quota for the model family is spent.
	KindQuota ExhaustionKind = iota
	// KindCapacity is a 503 "No capacity available for model X": that model is unavailable to that account right now.
	KindCapacity
	// KindUnavailable is a 404 NOT_FOUND for a generation request: the account is not entitled to that model.
	KindUnavailable
	// KindNeedsVerification is a 403 asking the user to verify the Google account (VALIDATION_REQUIRED):
	// the whole account is unusable until someone completes the verification in a browser.
	KindNeedsVerification
)

// verificationKey blocks every model on an account that Google wants verified.
const verificationKey = "acct:verify"

// verificationHold is how long such an account is skipped before it is tried again (it may have been
// verified in the meantime).
const verificationHold = 6 * time.Hour

// unavailableHold is how long an account that answered 404 for a model is skipped for that model.
const unavailableHold = 30 * time.Minute

// notFoundStormAccounts: this many distinct accounts answering 404 for the same model within
// notFoundStormWindow is treated as a Google-side outage, not missing entitlements.
const (
	notFoundStormAccounts = 3
	notFoundStormWindow   = 2 * time.Minute
)

// WithAccountPriority orders account selection: listed e-mails first (in the given order), every other
// account afterwards (least recently used first).
func WithAccountPriority(emails []string) FailoverOption {
	return func(f *FailoverEngine) { f.priority.Store(priorityMap(emails)) }
}

func priorityMap(emails []string) *map[string]int {
	m := make(map[string]int, len(emails))
	for _, e := range emails {
		if e = strings.ToLower(strings.TrimSpace(e)); e != "" {
			if _, dup := m[e]; !dup {
				// Consecutive positions: unlisted accounts rank at len(m)+1, so a gap left by a duplicate
				// or empty entry must not push a listed account behind them.
				m[e] = len(m)
			}
		}
	}
	return &m
}

func (f *FailoverEngine) priorities() map[string]int {
	if p := f.priority.Load(); p != nil {
		return *p
	}
	return nil
}

func (f *FailoverEngine) continueModels() []string {
	if p := f.continueWith.Load(); p != nil {
		return *p
	}
	return nil
}

// SetRouting hot-swaps account priority, continue_with and force_primary (as saved from the dashboard), so
// the next request routes by what the API just reported.
func (f *FailoverEngine) SetRouting(accountPriority, continueWith []string, forcePrimary bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.priority.Store(priorityMap(accountPriority))
	f.continueWith.Store(cleanModels(continueWith))
	f.forcePrimaryDisabled = !forcePrimary
}

// routingEnabledLocked reports whether priority / family-aware routing is active. It is opt-in
// (account_priority or fallback_rules configured) so legacy single-pool setups behave as before.
func (f *FailoverEngine) routingEnabledLocked() bool {
	return len(f.priorities()) > 0 || len(f.rules) > 0
}

func (f *FailoverEngine) routingEnabled() bool {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.routingEnabledLocked()
}

func catKey(cat ModelCategory) string { return "cat:" + cat.String() }
func modelKey(k string) string        { return "model:" + k }

// markInfo says when a mark was learned and, for model marks, the full model name. Peers may have different
// fallback rules (and so different route keys), so marks travel with the model name, not the local key.
type markInfo struct {
	since time.Time
	model string // "model:<normalized model id>", empty for family and verification marks
}

// shortening records that every block for a key was capped at cap at time at (a likely Google incident).
type shortening struct{ at, cap time.Time }

// mark records that an account cannot serve a family ("cat:…") or a specific model ("model:…") until t.
func (f *FailoverEngine) mark(accountID, key string, until time.Time) {
	f.markFrom(accountID, key, until, markInfo{since: time.Now()})
}

func (f *FailoverEngine) markFrom(accountID, key string, until time.Time, info markInfo) {
	f.exhMu.Lock()
	defer f.exhMu.Unlock()
	f.setMarkLocked(accountID, key, until, info)
}

func (f *FailoverEngine) setMarkLocked(accountID, key string, until time.Time, info markInfo) {
	if f.exhausted == nil {
		f.exhausted = make(map[string]map[string]time.Time)
		f.markMeta = make(map[string]map[string]markInfo)
	}
	if f.markMeta == nil {
		f.markMeta = make(map[string]map[string]markInfo)
	}
	m := f.exhausted[accountID]
	if m == nil {
		m = make(map[string]time.Time)
		f.exhausted[accountID] = m
	}
	m[key] = until
	mi := f.markMeta[accountID]
	if mi == nil {
		mi = make(map[string]markInfo)
		f.markMeta[accountID] = mi
	}
	mi[key] = info
}

func (f *FailoverEngine) marked(accountID string, keys ...string) bool {
	f.exhMu.Lock()
	defer f.exhMu.Unlock()
	m := f.exhausted[accountID]
	now := time.Now()
	for _, k := range keys {
		if until, ok := m[k]; ok {
			if now.Before(until) {
				return true
			}
			delete(m, k)
		}
	}
	return false
}

// freshBuckets returns the account's quota buckets, re-read from the database at most every bucketSnapTTL.
func (f *FailoverEngine) freshBuckets(ctx context.Context, accountID string) []cachedQuotaBucket {
	if f.quotaRepo == nil {
		return nil
	}
	f.bucketMu.Lock()
	if s, ok := f.bucketSnaps[accountID]; ok && time.Since(s.at) < bucketSnapTTL {
		b := s.buckets
		f.bucketMu.Unlock()
		return b
	}
	f.bucketMu.Unlock()

	qCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	db, err := f.quotaRepo.GetByAccountID(qCtx, accountID)
	var built []cachedQuotaBucket
	if err == nil {
		built = buildCachedBuckets(db)
	}
	f.bucketMu.Lock()
	if f.bucketSnaps == nil {
		f.bucketSnaps = make(map[string]*bucketSnap)
	}
	f.bucketSnaps[accountID] = &bucketSnap{at: time.Now(), buckets: built}
	f.bucketMu.Unlock()
	return built
}

// holdFor picks how long an exhausted family stays blocked: until the soonest known reset, clamped.
func (f *FailoverEngine) holdFor(ctx context.Context, accountID string, cat ModelCategory) time.Time {
	now := time.Now().UTC()
	var soonest time.Time
	for _, b := range f.freshBuckets(ctx, accountID) {
		if b.category != cat || !b.isExhausted() || b.resetTime.IsZero() || !b.resetTime.After(now) {
			continue
		}
		if soonest.IsZero() || b.resetTime.Before(soonest) {
			soonest = b.resetTime
		}
	}
	if soonest.IsZero() {
		return now.Add(holdDefault)
	}
	if min := now.Add(holdMin); soonest.Before(min) {
		return min
	}
	if max := now.Add(holdMax); soonest.After(max) {
		return max
	}
	return soonest
}

// eligible reports whether the account can currently serve the model family (and, when strictModel is
// set, that exact model). modelK is an optional per-model block key.
func (f *FailoverEngine) eligible(ctx context.Context, a *domain.Account, cat ModelCategory, strictModel, modelK string) bool {
	return f.ineligibleReason(ctx, a, cat, strictModel, modelK) == ""
}

// ineligibleReason explains why an account cannot serve the family/model right now ("" = it can).
func (f *FailoverEngine) ineligibleReason(ctx context.Context, a *domain.Account, cat ModelCategory, strictModel, modelK string) string {
	if a == nil {
		return "missing"
	}
	if a.Status == domain.AccountStatusDisabled || a.Status == domain.AccountStatusError {
		return "status-" + string(a.Status)
	}
	if f.marked(a.ID, verificationKey) {
		return "needs-google-verification"
	}
	if cat == CategoryUnknown {
		return ""
	}
	if strictModel != "" {
		if !f.accountKnownToServeModel(a.ID, strictModel) {
			return "not-entitled:" + strictModel
		}
	} else if !f.accountServesCategory(a.ID, cat) {
		return "not-entitled:" + cat.String()
	}
	if f.marked(a.ID, catKey(cat)) {
		return "blocked:" + catKey(cat)
	}
	if modelK != "" && f.marked(a.ID, modelKey(modelK)) {
		return "blocked:" + modelKey(modelK)
	}
	if cat == CategoryGemini && f.geminiQuotaOut(a.ID, modelK) {
		return "gemini-quota-0%"
	}
	if f.isPaidOnlyKey(modelK) && f.knownFreeAccount(a.ID) {
		return "paid-only"
	}
	buckets := f.freshBuckets(ctx, a.ID)
	if a.Status == domain.AccountStatusExhausted && len(buckets) == 0 {
		return "exhausted-no-quota-data"
	}
	now := time.Now().UTC()
	for i := range buckets {
		b := &buckets[i]
		if b.category == cat && b.isExhausted() && !b.hasReset(now) && bucketCoversModel(b, strictModel, modelK) {
			return "quota-bucket-0%:" + b.bucketIDLower
		}
	}
	return ""
}

// explainNoAccount logs, once per minute per model key, why no account could serve a model.
func (f *FailoverEngine) explainNoAccount(ctx context.Context, accounts []*domain.Account, cat ModelCategory, strictModel, modelK, model string) {
	k := "explain:" + model
	f.exhMu.Lock()
	if f.explained == nil {
		f.explained = make(map[string]time.Time)
	}
	if time.Since(f.explained[k]) < time.Minute {
		f.exhMu.Unlock()
		return
	}
	f.explained[k] = time.Now()
	f.exhMu.Unlock()
	var parts []string
	for _, a := range f.sortByPriority(accounts) {
		r := f.ineligibleReason(ctx, a, cat, strictModel, modelK)
		if r == "" {
			r = "ok"
		}
		parts = append(parts, strings.SplitN(a.Email, "@", 2)[0]+"="+r)
	}
	log.Printf("route: no account can serve %s; %s", model, strings.Join(parts, " "))
}

func (f *FailoverEngine) priorityOf(a *domain.Account) int {
	prio := f.priorities()
	if idx, ok := prio[strings.ToLower(a.Email)]; ok {
		return idx
	}
	return len(prio) + 1
}

// sortByPriority orders accounts: configured priority first, then least recently updated.
func (f *FailoverEngine) sortByPriority(accounts []*domain.Account) []*domain.Account {
	out := make([]*domain.Account, 0, len(accounts))
	for _, a := range accounts {
		if a != nil {
			out = append(out, a)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		pi, pj := f.priorityOf(out[i]), f.priorityOf(out[j])
		if pi != pj {
			return pi < pj
		}
		return out[i].UpdatedAt.Before(out[j].UpdatedAt)
	})
	return out
}

// bestEligible returns the highest-priority account that can serve the family, skipping excludeID.
func (f *FailoverEngine) bestEligible(ctx context.Context, accounts []*domain.Account, cat ModelCategory, excludeID, strictModel, modelK string) *domain.Account {
	for _, a := range f.sortByPriority(accounts) {
		if a.ID == excludeID {
			continue
		}
		if f.eligible(ctx, a, cat, strictModel, modelK) {
			return a
		}
	}
	return nil
}

// PickAccount chooses the account a request should use, applying the configured priority order
// (preferred accounts are returned to as soon as they have capacity again) and the per-model fallback
// rules (Gemini on any account first; the Claude target only when no account can serve the Gemini model).
// It returns the account and, when a rule already applies, the model the request must be rewritten to.
// A nil account means no pool account may serve model (a paid-only model with only free accounts left).
func (f *FailoverEngine) PickAccount(ctx context.Context, active *domain.Account, model string) (*domain.Account, string) {
	if f == nil || active == nil || !f.routingEnabled() {
		return active, ""
	}
	accounts, err := f.listAccounts(ctx)
	if err != nil || len(accounts) == 0 {
		return active, ""
	}

	for _, a := range accounts {
		f.ensureModelAvailabilityAsync(a) // non-blocking, deduplicated
	}

	f.mu.RLock()
	rule := f.ruleForLocked(model)
	fallbackOn := f.fallbackSecondaryEnabled
	f.mu.RUnlock()

	cat := CategorizeModel(model)
	modelK := ""
	if cat != CategoryUnknown {
		f.mu.RLock()
		modelK = f.routeKeyLocked(model)
		f.mu.RUnlock()
	}
	modelLess := cat == CategoryUnknown
	if modelLess {
		// Model lists, quota and tier lookups: show the account that actually serves what the user last
		// used (or the configured primary family before anything was sent), not a fixed favourite.
		cat, modelK = f.lastUsed()
		rule = nil
	} else {
		f.setLastUsed(cat, modelK)
	}

	best := f.bestEligible(ctx, accounts, cat, "", "", modelK)
	if best == nil && !modelLess {
		f.explainNoAccount(ctx, accounts, cat, "", modelK, model)
	}
	if best == nil && !modelLess && fallbackOn {
		if cand, tgt := f.firstServableTarget(ctx, accounts, f.continuationTargets(rule, nil, model), ""); cand != nil {
			return cand, tgt
		}
	}
	if best == nil {
		if !modelLess && f.ineligibleReason(ctx, active, cat, "", modelK) == "paid-only" {
			// Never send a paid-only model with a free account's token: nil tells the caller nothing can serve it.
			return nil, ""
		}
		return active, ""
	}
	if best.ID != active.ID {
		f.setActive(ctx, best.ID)
	}
	return best, ""
}

// setLastUsed remembers the model family (and rule key) of the latest generation request.
func (f *FailoverEngine) setLastUsed(cat ModelCategory, modelK string) {
	f.exhMu.Lock()
	f.lastCat, f.lastModelK = cat, modelK
	f.exhMu.Unlock()
}

// lastUsed returns the latest generation family, defaulting to the configured primary model's family.
func (f *FailoverEngine) lastUsed() (ModelCategory, string) {
	f.exhMu.Lock()
	cat, k := f.lastCat, f.lastModelK
	f.exhMu.Unlock()
	if cat == CategoryUnknown {
		f.mu.RLock()
		cat = f.primaryCat
		f.mu.RUnlock()
	}
	return cat, k
}

// handleRoutedExhaustionLocked is the HandleExhaustion implementation when priority/rule routing is on.
// handled=false means the model is not covered (legacy handling continues).
func (f *FailoverEngine) handleRoutedExhaustionLocked(
	ctx context.Context,
	acc *domain.Account,
	failedModel string,
	kind ExhaustionKind,
	events *[]*domain.ProxyEvent,
) (FailoverAction, string, *domain.Account, error, bool) {
	cat := CategorizeModel(failedModel)
	if cat == CategoryUnknown {
		return ActionNone, "", nil, nil, false
	}
	rule := f.ruleForLocked(failedModel)
	primary := f.effectivePrimaryModel()

	modelK := f.routeKeyLocked(failedModel)
	f.markExhaustedLocked(ctx, acc, failedModel, kind)

	accounts, err := f.listAccounts(ctx)
	if err != nil {
		return ActionRotateAccount, primary, nil, err, true
	}

	if rule != nil || cat == CategoryGemini {
		// 1. Same model on the next preferred account.
		if next := f.bestEligible(ctx, accounts, cat, acc.ID, "", modelK); next != nil {
			if orig := originalModelFrom(ctx); orig != "" && !strings.EqualFold(NormalizeModelName(orig), NormalizeModelName(failedModel)) {
				// failedModel is already a fallback target: keep it on the next account instead of
				// restarting from the original model, which has already failed.
				*events = append(*events, &domain.ProxyEvent{
					Type:      domain.EventTypeModelFallback,
					AccountID: next.ID,
					Message:   fmt.Sprintf("%s unavailable on %s; continuing on %s", failedModel, acc.Email, next.Email),
					Details:   map[string]any{"failed_model": failedModel, "target_model": failedModel, "served_by": next.ID, "mode": "fallback_account_retry", "reason": kindName(kind)},
					Timestamp: time.Now().UTC(),
				})
				return ActionFallbackSecondary, failedModel, next, nil, true
			}
			f.setActive(ctx, next.ID)
			*events = append(*events, &domain.ProxyEvent{
				Type:      domain.EventTypeAccountSwitched,
				AccountID: next.ID,
				Message:   fmt.Sprintf("%s unavailable on %s; continuing on %s", failedModel, acc.Email, next.Email),
				Details:   map[string]any{"from": acc.ID, "to": next.ID, "model": failedModel, "reason": kindName(kind)},
				Timestamp: time.Now().UTC(),
			})
			return ActionRotateAccount, primary, next, nil, true
		}
		// 2. Nobody can serve the model any more: walk the rule's chain, then continue with any model from
		//    continue_with that some account can serve.
		if f.fallbackSecondaryEnabled {
			// A fallback target that fails continues along the ORIGINAL model's chain (carbon -> neon -> Opus),
			// not along the target's own rule (neon -> hydrogen), so a chain never wanders below what its
			// rule allows.
			targetsRule, chain := rule, []string(nil)
			if origRule := f.ruleForLocked(originalModelFrom(ctx)); origRule != nil && origRule != rule && inChain(origRule.targets, f.chainEntry(origRule.targets, failedModel)) {
				targetsRule, chain = nil, chainAfter(origRule.targets, f.chainEntry(origRule.targets, failedModel))
			}
			if cand, tgt := f.firstServableTargetLocked(ctx, accounts, f.continuationTargets(targetsRule, chain, failedModel, originalModelFrom(ctx)), ""); cand != nil {
				*events = append(*events, &domain.ProxyEvent{
					Type:      domain.EventTypeModelFallback,
					AccountID: cand.ID,
					Message:   fmt.Sprintf("%s unavailable on all accounts; falling back to %s on %s", failedModel, tgt, cand.Email),
					Details: map[string]any{
						"failed_model": failedModel, "target_model": tgt,
						"served_by": cand.ID, "mode": "rule_pool_fallback", "reason": kindName(kind),
					},
					Timestamp: time.Now().UTC(),
				})
				return ActionFallbackSecondary, tgt, cand, nil, true
			}
		}
		return ActionRotateAccount, primary, nil, domain.ErrNoAvailableAccount, true
	}

	// A Claude request failed (directly requested, or as the fallback target): try the next account that
	// can serve this exact Claude model; otherwise the whole pool is out.
	if next := f.bestEligible(ctx, accounts, cat, acc.ID, failedModel, modelK); next != nil {
		*events = append(*events, &domain.ProxyEvent{
			Type:      domain.EventTypeModelFallback,
			AccountID: next.ID,
			Message:   fmt.Sprintf("%s exhausted on %s; continuing on %s", failedModel, acc.Email, next.Email),
			Details:   map[string]any{"failed_model": failedModel, "target_model": failedModel, "served_by": next.ID, "mode": "claude_account_retry"},
			Timestamp: time.Now().UTC(),
		})
		return ActionFallbackSecondary, failedModel, next, nil, true
	}
	// This Claude model is out everywhere. Continue down a fallback chain only when the request started as a
	// rule-covered model (e.g. neon -> Opus -> hydrogen); a model the user picked directly is never swapped.
	var chain []string
	if r := f.ruleForLocked(originalModelFrom(ctx)); r != nil {
		chain = chainAfter(r.targets, f.chainEntry(r.targets, failedModel))
	}
	rest := f.continuationTargets(nil, chain, failedModel, originalModelFrom(ctx))
	if len(rest) > 0 && f.fallbackSecondaryEnabled {
		if cand, tgt := f.firstServableTargetLocked(ctx, accounts, rest, ""); cand != nil {
			*events = append(*events, &domain.ProxyEvent{
				Type:      domain.EventTypeModelFallback,
				AccountID: cand.ID,
				Message:   fmt.Sprintf("%s exhausted on all accounts; continuing with %s on %s", failedModel, tgt, cand.Email),
				Details:   map[string]any{"failed_model": failedModel, "target_model": tgt, "served_by": cand.ID, "mode": "rule_chain"},
				Timestamp: time.Now().UTC(),
			})
			return ActionFallbackSecondary, tgt, cand, nil, true
		}
	}
	return ActionRotateAccount, primary, nil, domain.ErrNoAvailableAccount, true
}

// firstServableTarget returns the first model in targets that some account can serve, and that account.
// It must be called WITHOUT f.mu held (use firstServableTargetLocked inside locked sections).
func (f *FailoverEngine) firstServableTarget(ctx context.Context, accounts []*domain.Account, targets []string, excludeID string) (*domain.Account, string) {
	f.mu.RLock()
	keys := make([]string, len(targets))
	for i, t := range targets {
		keys[i] = f.routeKeyLocked(t)
	}
	f.mu.RUnlock()
	return f.firstServableTargetWithKeys(ctx, accounts, targets, keys, excludeID)
}

// firstServableTargetLocked is firstServableTarget for callers that already hold f.mu.
func (f *FailoverEngine) firstServableTargetLocked(ctx context.Context, accounts []*domain.Account, targets []string, excludeID string) (*domain.Account, string) {
	keys := make([]string, len(targets))
	for i, t := range targets {
		keys[i] = f.routeKeyLocked(t)
	}
	return f.firstServableTargetWithKeys(ctx, accounts, targets, keys, excludeID)
}

func (f *FailoverEngine) firstServableTargetWithKeys(ctx context.Context, accounts []*domain.Account, targets, keys []string, excludeID string) (*domain.Account, string) {
	for i, t := range targets {
		cat := CategorizeModel(t)
		strict, key := "", keys[i]
		if cat == CategoryClaudeGPT {
			if r := f.resolveModelID(t); r != t {
				log.Printf("route: fallback target %s is not offered by any account; using %s", t, r)
				t, key = r, strings.ToLower(NormalizeModelName(r))
			}
			strict = t
		}
		if cand := f.bestEligible(ctx, accounts, cat, excludeID, strict, key); cand != nil {
			return cand, t
		}
	}
	return nil, ""
}

// chainAfter returns the targets that follow model in chain (nil when model is not in it).
// inChain reports whether model is one of the chain's targets.
func inChain(chain []string, model string) bool {
	m := strings.ToLower(NormalizeModelName(model))
	for _, t := range chain {
		if strings.EqualFold(t, m) {
			return true
		}
	}
	return false
}

func chainAfter(chain []string, model string) []string {
	m := strings.ToLower(NormalizeModelName(model))
	for i, t := range chain {
		if strings.EqualFold(t, m) {
			return chain[i+1:]
		}
	}
	return nil
}

type originalModelKey struct{}

// WithOriginalModel records the model the client originally asked for, so fallback decisions made after
// a rewrite (e.g. neon was rewritten to Opus) know where the request came from.
func WithOriginalModel(ctx context.Context, model string) context.Context {
	return context.WithValue(ctx, originalModelKey{}, model)
}

func originalModelFrom(ctx context.Context) string {
	m, _ := ctx.Value(originalModelKey{}).(string)
	return m
}

func kindName(k ExhaustionKind) string {
	switch k {
	case KindCapacity:
		return "capacity_503"
	case KindUnavailable:
		return "not_found_404"
	case KindNeedsVerification:
		return "verification_required_403"
	}
	return "quota_429"
}

// routeKeyLocked is the per-model block key: the rule's family token (all thinking levels of a model share
// one quota, e.g. "neon") or the normalized model ID for models without a rule.
func (f *FailoverEngine) routeKeyLocked(model string) string {
	if r := f.ruleForLocked(model); r != nil {
		return r.matchLower
	}
	return strings.ToLower(NormalizeModelName(model))
}

// IsCapacityResponse reports a 503 "No capacity available for model X" upstream answer.
func IsCapacityResponse(statusCode int, body []byte) bool {
	return statusCode == 503 && strings.Contains(string(body), "No capacity available for model")
}

// WithMarkListener registers a callback invoked whenever this instance learns that an account cannot
// serve a model family/model until a given time (used to share that knowledge with peer instances).
func WithMarkListener(fn func(SharedMark)) FailoverOption {
	return func(f *FailoverEngine) { f.markListener = fn }
}

// SharedMark is an exhaustion fact exchanged with peer instances (accounts are identified by e-mail).
// Model marks carry the full model ID ("model:gemini-4-neon-high"), never a local rule key, so peers with
// different fallback rules agree on what is blocked. Since is when the fact was first learned.
type SharedMark struct {
	Email string
	Key   string
	Until time.Time
	Since time.Time
}

func (i markInfo) sharedKey(localKey string) string {
	if i.model != "" {
		return i.model
	}
	return localKey
}

// ExportMarks returns every currently active exhaustion mark.
func (f *FailoverEngine) ExportMarks(ctx context.Context) []SharedMark {
	accounts, err := f.listAccounts(ctx)
	if err != nil {
		return nil
	}
	emailByID := make(map[string]string, len(accounts))
	for _, a := range accounts {
		if a != nil {
			emailByID[a.ID] = strings.ToLower(a.Email)
		}
	}
	now := time.Now()
	f.exhMu.Lock()
	defer f.exhMu.Unlock()
	var out []SharedMark
	for id, m := range f.exhausted {
		email, ok := emailByID[id]
		if !ok {
			continue
		}
		for k, until := range m {
			if now.Before(until) {
				info := f.markMeta[id][k]
				out = append(out, SharedMark{Email: email, Key: info.sharedKey(k), Until: until, Since: info.since})
			}
		}
	}
	return out
}

// ImportMarks applies marks learned by a peer. Unknown accounts and expired marks are ignored, marks are
// only ever extended (never shortened), and a peer can block an account for at most holdMax from now.
// A mark learned before this instance shortened that model's blocks (a likely Google incident) is capped
// the same way, so a stale copy cannot bring a long block back; a newer exhaustion is still accepted.
// Imported marks are not re-announced, so peers cannot ping-pong. Returns how many marks were applied.
func (f *FailoverEngine) ImportMarks(ctx context.Context, marks []SharedMark) int {
	if len(marks) == 0 {
		return 0
	}
	// Map each peer model ID to this instance's route key (its fallback rules may differ).
	localKeys := make([]string, len(marks))
	f.mu.RLock()
	for i, m := range marks {
		localKeys[i] = m.Key
		if model, ok := strings.CutPrefix(m.Key, "model:"); ok && model != "" {
			localKeys[i] = modelKey(f.routeKeyLocked(model))
		}
	}
	f.mu.RUnlock()
	accounts, err := f.listAccounts(ctx)
	if err != nil {
		return 0
	}
	idByEmail := make(map[string]string, len(accounts))
	for _, a := range accounts {
		if a != nil {
			idByEmail[strings.ToLower(a.Email)] = a.ID
		}
	}
	now := time.Now()
	limit := now.Add(holdMax)
	applied := 0
	f.exhMu.Lock()
	defer f.exhMu.Unlock()
	if f.exhausted == nil {
		f.exhausted = make(map[string]map[string]time.Time)
	}
	for i, m := range marks {
		key := localKeys[i]
		id, ok := idByEmail[strings.ToLower(strings.TrimSpace(m.Email))]
		if !ok || !now.Before(m.Until) || !(strings.HasPrefix(key, "cat:") || strings.HasPrefix(key, "model:") || key == verificationKey) {
			continue
		}
		until := m.Until
		if until.After(limit) {
			until = limit
		}
		if s, ok := f.shortened[key]; ok && m.Since.Before(s.at) && until.After(s.cap) {
			until = s.cap
			if !now.Before(until) {
				continue
			}
		}
		if existing, ok := f.exhausted[id][key]; ok && !until.After(existing) {
			continue
		}
		info := markInfo{since: m.Since}
		if strings.HasPrefix(m.Key, "model:") {
			info.model = m.Key
		}
		f.setMarkLocked(id, key, until, info)
		applied++
	}
	return applied
}

// IsCatalogPath reports Cloud Code calls whose answer defines the client's model catalog and tier.
// They must come from one stable account: if consecutive catalog refreshes came from accounts with
// different model sets, the client could hold a model key that its newest catalog no longer contains
// ("unknown model key MODEL_PLACEHOLDER_Mxxx").
func IsCatalogPath(path string) bool {
	return strings.Contains(path, ":fetchAvailableModels") || strings.Contains(path, ":loadCodeAssist")
}

// CatalogAccount returns the account catalog calls are served from: the highest-priority account that is
// not disabled or in error. Quota exhaustion does not matter here (the catalog does not depend on quota),
// which keeps the answer stable while traffic moves between accounts.
func (f *FailoverEngine) CatalogAccount(ctx context.Context, active *domain.Account) *domain.Account {
	if f == nil || active == nil || !f.routingEnabled() {
		return active
	}
	accounts, err := f.listAccounts(ctx)
	if err != nil {
		return active
	}
	for _, a := range f.sortByPriority(accounts) {
		if a.Status != domain.AccountStatusDisabled && a.Status != domain.AccountStatusError {
			return a
		}
	}
	return active
}

// WithContinueWith sets the last-resort model list: when a request's model (and its rule chain) cannot be
// served by any account, the request continues with the first model of this list that some account can
// serve, instead of failing with 429.
func WithContinueWith(models []string) FailoverOption {
	return func(f *FailoverEngine) { f.continueWith.Store(cleanModels(models)) }
}

func cleanModels(models []string) *[]string {
	var out []string
	for _, m := range models {
		if m = strings.TrimSpace(m); m != "" {
			out = append(out, m)
		}
	}
	return &out
}

// continuationTargets builds the ordered fallback list: the rule's chain (or an explicit chain remainder),
// then continue_with. Models that share a route key with any excluded model (the failed / original model)
// are skipped so a request never "falls back" to the model that just failed. Duplicates are removed.
// Safe to call with or without f.mu held (rules are only read via the rule passed in).
func (f *FailoverEngine) continuationTargets(rule *fallbackRule, chain []string, exclude ...string) []string {
	if rule != nil && chain == nil {
		chain = rule.targets
	}
	skip := map[string]bool{}
	for _, e := range exclude {
		if e = strings.ToLower(NormalizeModelName(e)); e != "" {
			skip[e] = true
			skip[f.routeKeyNoLock(e)] = true
		}
	}
	seen := map[string]bool{}
	var out []string
	for _, list := range [][]string{chain, f.continueModels()} {
		for _, m := range list {
			lm := strings.ToLower(NormalizeModelName(m))
			if lm == "" || seen[lm] || skip[lm] || skip[f.routeKeyNoLock(lm)] {
				continue
			}
			seen[lm] = true
			out = append(out, m)
		}
	}
	return out
}

// routeKeyNoLock mirrors routeKeyLocked using the lock-free paid-only/rule snapshot: the rule family token
// when a rule matches, else the normalized model ID. Rules are set at construction time.
func (f *FailoverEngine) routeKeyNoLock(model string) string {
	lower := strings.ToLower(NormalizeModelName(model))
	for _, r := range f.rulesSnapshot() {
		if strings.Contains(lower, r) {
			return r
		}
	}
	return lower
}

// notFoundStorm records a 404 for (account, model) and reports whether enough distinct accounts answered
// 404 for that model recently to call it an outage.
func (f *FailoverEngine) notFoundStorm(accountID, modelK string) bool {
	f.exhMu.Lock()
	defer f.exhMu.Unlock()
	if f.recent404 == nil {
		f.recent404 = make(map[string]map[string]time.Time)
	}
	m := f.recent404[modelK]
	if m == nil {
		m = make(map[string]time.Time)
		f.recent404[modelK] = m
	}
	now := time.Now()
	m[accountID] = now
	n := 0
	for id, at := range m {
		if now.Sub(at) > notFoundStormWindow {
			delete(m, id)
			continue
		}
		n++
	}
	return n >= notFoundStormAccounts
}

// shortenModelBlocks caps every account's block for key at until.
func (f *FailoverEngine) shortenModelBlocks(key string, until time.Time) {
	f.exhMu.Lock()
	defer f.exhMu.Unlock()
	for _, m := range f.exhausted {
		if cur, ok := m[key]; ok && cur.After(until) {
			m[key] = until
		}
	}
	if f.shortened == nil {
		f.shortened = make(map[string]shortening)
	}
	now := time.Now()
	for k, s := range f.shortened {
		if now.Sub(s.at) > holdMax {
			delete(f.shortened, k)
		}
	}
	f.shortened[key] = shortening{at: now, cap: until}
}

const accountsCacheTTL = time.Second

// listAccounts returns the pool's accounts from a 1-second cache (every request needs the list; the
// database has a single connection). Callers get private copies they may modify freely.
func (f *FailoverEngine) listAccounts(ctx context.Context) ([]*domain.Account, error) {
	f.acctMu.Lock()
	cached, at := f.acctCache, f.acctCacheAt
	f.acctMu.Unlock()
	if cached == nil || time.Since(at) > accountsCacheTTL {
		fresh, err := f.accountRepo.List(ctx)
		if err != nil {
			return nil, err
		}
		f.acctMu.Lock()
		f.acctCache, f.acctCacheAt = fresh, time.Now()
		f.acctMu.Unlock()
		cached = fresh
	}
	out := make([]*domain.Account, 0, len(cached))
	for _, a := range cached {
		if a != nil {
			cp := *a
			out = append(out, &cp)
		}
	}
	return out, nil
}

// invalidateAccounts drops the cached list after this engine changed account state.
func (f *FailoverEngine) invalidateAccounts() {
	f.acctMu.Lock()
	f.acctCache = nil
	f.acctMu.Unlock()
}

// setActive switches the sticky active account and refreshes the cached list.
func (f *FailoverEngine) setActive(ctx context.Context, id string) {
	_ = f.accountRepo.SetActive(ctx, id)
	f.invalidateAccounts()
}

// ServeChain returns every model a request for orig may be served by, in order: orig itself, then its rule
// chain and continue_with.
func (f *FailoverEngine) ServeChain(orig string) []string {
	if f == nil || orig == "" {
		return nil
	}
	f.mu.RLock()
	rule := f.ruleForLocked(orig)
	f.mu.RUnlock()
	return append([]string{orig}, f.continuationTargets(rule, nil, orig)...)
}

// markExhaustedLocked blocks acc for what just failed. Claude/GPT share one quota per account, so a Claude 429
// blocks the family; Gemini quotas are per model, so Gemini failures only block that model.
func (f *FailoverEngine) markExhaustedLocked(ctx context.Context, acc *domain.Account, failedModel string, kind ExhaustionKind) {
	cat := CategorizeModel(failedModel)
	modelK := f.routeKeyLocked(failedModel)
	var markKey string
	var markUntil time.Time
	switch {
	case kind == KindNeedsVerification:
		markKey, markUntil = verificationKey, time.Now().Add(verificationHold)
		log.Printf("route: %s needs Google account verification; skipping it for %s (verify it in a browser signed in as that account)", acc.Email, verificationHold)
	case kind == KindUnavailable:
		hold := unavailableHold
		if f.notFoundStorm(acc.ID, modelK) {
			// Many accounts say "not found" at once: most likely a Google incident. Block only briefly, and
			// shorten blocks already placed for this model so traffic resumes as soon as Google recovers.
			hold = capacityHold
			f.shortenModelBlocks(modelKey(modelK), time.Now().Add(capacityHold))
		}
		markKey, markUntil = modelKey(modelK), time.Now().Add(hold)
	case kind == KindCapacity:
		markKey, markUntil = modelKey(modelK), time.Now().Add(capacityHold)
	case cat == CategoryClaudeGPT:
		markKey, markUntil = catKey(cat), f.holdFor(ctx, acc.ID, cat)
	default:
		markKey, markUntil = modelKey(modelK), f.holdFor(ctx, acc.ID, cat)
	}
	info := markInfo{since: time.Now()}
	if strings.HasPrefix(markKey, "model:") {
		info.model = modelKey(strings.ToLower(NormalizeModelName(failedModel)))
	}
	f.markFrom(acc.ID, markKey, markUntil, info)
	if f.markListener != nil {
		f.markListener(SharedMark{Email: acc.Email, Key: info.sharedKey(markKey), Until: markUntil, Since: info.since})
	}

}

// RecordExhaustion only remembers that acc failed for model (so later requests avoid it), without choosing
// where to go next. Used when a request is out of time and will not be retried.
func (f *FailoverEngine) RecordExhaustion(ctx context.Context, acc *domain.Account, model string, kind ExhaustionKind) {
	if f == nil || acc == nil || CategorizeModel(model) == CategoryUnknown {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.routingEnabledLocked() {
		f.markExhaustedLocked(ctx, acc, model, kind)
	}
}

// bucketCoversModel reports whether an exhausted quota bucket applies to the requested model. Family-wide
// buckets ("gemini-5h", "3p-weekly") cover every model; a model-specific one (a Pro-only or Flash-only bucket)
// covers only models of that kind, so an exhausted Pro bucket does not block Flash.
func bucketCoversModel(b *cachedQuotaBucket, strictModel, modelK string) bool {
	m := strings.ToLower(NormalizeModelName(strictModel))
	if m == "" {
		m = strings.ToLower(NormalizeModelName(modelK))
	}
	if m == "" || b.hasPro == b.hasFlash {
		return true
	}
	if strings.Contains(b.bucketIDLower, m) || strings.Contains(b.displayNameLower, m) {
		return true
	}
	return (b.hasPro && strings.Contains(m, "pro")) || (b.hasFlash && strings.Contains(m, "flash"))
}

// chainEntry maps a model that was actually sent back to its entry in a configured chain. A Claude target may
// have been sent under a newer ID (claude-opus-5-5-medium resolved to claude-opus-5-6-medium); the chain still
// holds the configured name, and continuing after a failure needs that position. Unknown models are returned as is.
func (f *FailoverEngine) chainEntry(chain []string, sent string) string {
	if inChain(chain, sent) {
		return sent
	}
	want := strings.ToLower(NormalizeModelName(sent))
	for _, t := range chain {
		if strings.EqualFold(NormalizeModelName(f.resolveModelID(t)), want) {
			return t
		}
	}
	return sent
}
