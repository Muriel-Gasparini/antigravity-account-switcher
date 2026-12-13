package proxy

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Muriel-Gasparini/antigravity-account-switcher/internal/config"
	"github.com/Muriel-Gasparini/antigravity-account-switcher/internal/domain"
)

var userRules = []config.FallbackRule{
	{Match: "hydrogen", Target: "claude-sonnet-5-5-medium"},
	{Match: "neon", Target: "claude-opus-5-5-medium", Then: []string{"gemini-4-hydrogen-high"}, PaidOnly: true},
	{Match: "carbon", Target: "claude-opus-5-5-high", Then: []string{"gemini-4-hydrogen-high"}, PaidOnly: true},
}

// rulesLister: "heavy-*" tokens may use Claude, "swarm-*" tokens only see "-disabled" placeholders.
func rulesLister(ctx context.Context, token string) ([]*domain.ModelInfo, error) {
	switch {
	case len(token) >= 5 && token[:5] == "heavy":
		return []*domain.ModelInfo{
			{ID: "claude-sonnet-5-5-medium"}, {ID: "claude-sonnet-5-5-high"}, {ID: "claude-opus-5-5-medium"}, {ID: "claude-opus-5-5-high"},
			{ID: "gemini-4-hydrogen-high"},
		}, nil
	case len(token) >= 5 && token[:5] == "swarm":
		return []*domain.ModelInfo{
			{ID: "claude-sonnet-5-5-disabled"}, {ID: "claude-opus-5-5-disabled"},
			{ID: "gemini-4-hydrogen-high"},
		}, nil
	}
	return nil, errors.New("lookup failed")
}

var userPriority = []string{"u@x", "h1@x", "h2@x"}

func newRulesEngine(repo *mockAccountRepo, opts ...FailoverOption) *FailoverEngine {
	base := []FailoverOption{
		WithModelFallback("gemini-pro-orchestrator-argon", "claude-sonnet-5-5-high", true),
		WithModelAvailability(rulesLister),
		WithFallbackRules(userRules),
		WithAccountPriority(userPriority),
	}
	e := NewFailoverEngine(repo, nil, nil, append(base, opts...)...)
	e.prefetchPoolAvailability(context.Background()) // deterministic warm-up
	return e
}

// pool builds: u (preferred heavy, currently NOT active), h1/h2 (heavy), s1/s2 (swarm, s1 is the sticky active).
func pool() *mockAccountRepo {
	repo := newMockAccountRepo()
	now := time.Now().UTC()
	add := func(id, email, token string, active bool, age time.Duration) {
		repo.addAccount(&domain.Account{ID: id, Email: email, AccessToken: token, Status: domain.AccountStatusActive, IsActive: active, UpdatedAt: now.Add(-age)})
	}
	add("u", "u@x", "heavy-u", false, time.Hour)
	add("h1", "h1@x", "heavy-1", false, 2*time.Hour)
	add("h2", "h2@x", "heavy-2", false, 3*time.Hour)
	add("s1", "s1@x", "swarm-1", true, 4*time.Hour)
	add("s2", "s2@x", "swarm-2", false, 5*time.Hour)
	return repo
}

func get(repo *mockAccountRepo, id string) *domain.Account {
	a, _ := repo.GetByID(context.Background(), id)
	return a
}

func TestRouting_PreferredAccountWinsAndBecomesActive(t *testing.T) {
	ctx := context.Background()
	repo := pool()
	engine := newRulesEngine(repo)

	acc, tgt := engine.PickAccount(ctx, get(repo, "s1"), "gemini-4-neon-high")
	if acc.ID != "u" || tgt != "" {
		t.Fatalf("expected preferred account u without rewrite, got %s %q", acc.ID, tgt)
	}
	if active, _ := repo.GetActive(ctx); active.ID != "u" {
		t.Fatalf("sticky active account must move to u, got %s", active.ID)
	}
	// Model-less calls (model list / tier lookup) are routed to the preferred account without moving the pointer.
	acc, _ = engine.PickAccount(ctx, get(repo, "s1"), "")
	if acc.ID != "u" {
		t.Fatalf("model-less call must see the best tier (u), got %s", acc.ID)
	}
}

func TestRouting_GeminiGoesThroughPriorityOrderBeforeClaude(t *testing.T) {
	ctx := context.Background()
	repo := pool()
	engine := newRulesEngine(repo)
	model := "gemini-4-neon-high"

	// Neon runs out on each paid account in priority order: u -> h1 -> h2 (free accounts are never tried for neon).
	for i, id := range []string{"u", "h1"} {
		action, _, next, err := engine.HandleExhaustion(ctx, get(repo, id), model)
		want := []string{"h1", "h2"}[i]
		if err != nil || action != ActionRotateAccount || next == nil || next.ID != want {
			t.Fatalf("step %d (%s): expected rotation to %s, got action=%v next=%+v err=%v", i, id, want, action, next, err)
		}
	}
	// Last paid account out -> only now the Claude target is used, on the preferred Claude-capable account.
	action, target, next, err := engine.HandleExhaustion(ctx, get(repo, "h2"), model)
	if err != nil || action != ActionFallbackSecondary || target != "claude-opus-5-5-medium" || next == nil || next.ID != "u" {
		t.Fatalf("expected Claude fallback (opus-medium) on u, got action=%v target=%q next=%+v err=%v", action, target, next, err)
	}
	// Subsequent requests go straight to Claude: no more doomed Gemini attempts.
	acc, tgt := engine.PickAccount(ctx, get(repo, "s1"), model)
	if acc.ID != "u" || tgt != "claude-opus-5-5-medium" {
		t.Fatalf("expected direct route u/opus-medium, got %s %q", acc.ID, tgt)
	}
	// Gemini quotas are tracked per model here: hydrogen is unaffected.
	if acc, tgt := engine.PickAccount(ctx, get(repo, "s1"), "gemini-4-hydrogen-high"); tgt != "" || acc.ID != "u" {
		t.Fatalf("hydrogen must still be served as Gemini by u, got %s %q", acc.ID, tgt)
	}
}

func TestRouting_PaidOnlyNeverTriesFreeAccounts(t *testing.T) {
	ctx := context.Background()
	repo := pool()
	engine := newRulesEngine(repo)
	// Even with every paid account blocked for neon, a free account is never picked for neon itself.
	for _, id := range []string{"u", "h1", "h2"} {
		engine.HandleExhaustion(ctx, get(repo, id), "gemini-4-neon-high")
		engine.HandleExhaustion(ctx, get(repo, id), "claude-opus-5-5-medium")
		engine.HandleExhaustion(ctx, get(repo, id), "gemini-4-hydrogen-high") // paid Gemini quota done
	}
	acc, tgt := engine.PickAccount(ctx, get(repo, "u"), "gemini-4-neon-high")
	if tgt != "gemini-4-hydrogen-high" || (acc.ID != "s1" && acc.ID != "s2") {
		t.Fatalf("with all paid quota done, neon must fall back to hydrogen on a free account, got %s %q", acc.ID, tgt)
	}
}

func TestRouting_HydrogenFallbackPrefersPaidAccounts(t *testing.T) {
	ctx := context.Background()
	repo := pool()
	engine := newRulesEngine(repo)
	for _, id := range []string{"u", "h1", "h2"} {
		engine.HandleExhaustion(ctx, get(repo, id), "gemini-4-neon-high")
		engine.HandleExhaustion(ctx, get(repo, id), "claude-opus-5-5-medium")
	}
	// Paid accounts still have hydrogen quota: the hydrogen fallback stays on them.
	if acc, tgt := engine.PickAccount(ctx, get(repo, "s1"), "gemini-4-neon-high"); tgt != "gemini-4-hydrogen-high" || acc.ID != "u" {
		t.Fatalf("hydrogen fallback must use paid accounts first, got %s %q", acc.ID, tgt)
	}
}

func TestRouting_EachFamilyMapsToItsTarget(t *testing.T) {
	cases := []struct{ model, want string }{
		{"gemini-4-hydrogen-high", "claude-sonnet-5-5-medium"},
		{"gemini-4-neon", "claude-opus-5-5-medium"},
		{"gemini-4-carbon-low", "claude-opus-5-5-high"},
	}
	for _, tc := range cases {
		ctx := context.Background()
		repo := pool()
		engine := newRulesEngine(repo)
		for _, id := range []string{"u", "h1", "h2", "s1", "s2"} {
			engine.HandleExhaustion(ctx, get(repo, id), tc.model)
		}
		action, target, next, err := engine.HandleExhaustion(ctx, get(repo, "s1"), tc.model)
		if err != nil || action != ActionFallbackSecondary || target != tc.want || next == nil || next.ID != "u" {
			t.Errorf("%s: got action=%v target=%q next=%+v err=%v, want %q on u", tc.model, action, target, next, err, tc.want)
		}
	}
}

func TestRouting_ClaudeNeverRoutedToSwarmAndPoolExhaustionReported(t *testing.T) {
	ctx := context.Background()
	repo := pool()
	engine := newRulesEngine(repo)

	// A Claude request failing on u continues (same model) on the next heavy account...
	action, target, next, err := engine.HandleExhaustion(ctx, get(repo, "u"), "claude-opus-5-5-high")
	if err != nil || action != ActionFallbackSecondary || target != "claude-opus-5-5-high" || next.ID != "h1" {
		t.Fatalf("expected same Claude model on h1, got action=%v target=%q next=%+v err=%v", action, target, next, err)
	}
	engine.HandleExhaustion(ctx, get(repo, "h1"), "claude-opus-5-5-high")
	// ...and when all heavy accounts are out the pool is exhausted (swarm accounts can't serve Claude).
	_, _, next, err = engine.HandleExhaustion(ctx, get(repo, "h2"), "claude-opus-5-5-high")
	if !errors.Is(err, domain.ErrNoAvailableAccount) || next != nil {
		t.Fatalf("expected pool exhaustion, got next=%+v err=%v", next, err)
	}
}

func TestRouting_CapacityIsPerModelNotPerFamily(t *testing.T) {
	ctx := context.Background()
	repo := pool()
	engine := newRulesEngine(repo)

	// hydrogen has no capacity on u (503) -> hydrogen moves on, but neon on u is still fine.
	action, _, next, err := engine.HandleExhaustionKind(ctx, get(repo, "u"), "gemini-4-hydrogen-high", KindCapacity)
	if err != nil || action != ActionRotateAccount || next.ID != "h1" {
		t.Fatalf("expected hydrogen to continue on h1, got action=%v next=%+v err=%v", action, next, err)
	}
	if acc, tgt := engine.PickAccount(ctx, get(repo, "s1"), "gemini-4-neon-high"); acc.ID != "u" || tgt != "" {
		t.Fatalf("neon must still be served by u, got %s %q", acc.ID, tgt)
	}
	if acc, _ := engine.PickAccount(ctx, get(repo, "s1"), "gemini-4-hydrogen-high"); acc.ID != "h1" {
		t.Fatalf("hydrogen must skip u, got %s", acc.ID)
	}
}

func TestRouting_PreferredAccountReturnsAfterBlockExpires(t *testing.T) {
	ctx := context.Background()
	repo := pool()
	engine := newRulesEngine(repo)
	engine.HandleExhaustion(ctx, get(repo, "u"), "gemini-4-neon-high")
	if acc, _ := engine.PickAccount(ctx, get(repo, "h1"), "gemini-4-neon-high"); acc.ID != "h1" {
		t.Fatalf("while u is blocked h1 should serve, got %s", acc.ID)
	}
	// Expire the block.
	engine.exhMu.Lock()
	for _, m := range engine.exhausted {
		for k := range m {
			m[k] = time.Now().Add(-time.Second)
		}
	}
	engine.exhMu.Unlock()
	if acc, _ := engine.PickAccount(ctx, get(repo, "h1"), "gemini-4-neon-high"); acc.ID != "u" {
		t.Fatalf("preferred account u must be used again once it recovers, got %s", acc.ID)
	}
}

func TestRouting_ForcePrimarySwitch(t *testing.T) {
	repo := newMockAccountRepo()
	engine := newRulesEngine(repo)
	if engine.shouldForcePrimary("gemini-4-hydrogen-high") {
		t.Errorf("rule-covered model must never be rewritten to the primary")
	}
	if !engine.shouldForcePrimary("gemini-3-flash") {
		t.Errorf("legacy force-primary should still apply to uncovered models by default")
	}
	if newRulesEngine(repo, WithForcePrimary(false)).shouldForcePrimary("gemini-3-flash") {
		t.Errorf("force_primary=false must disable rewriting entirely")
	}
}

func TestIsCapacityResponse(t *testing.T) {
	body := []byte(`{"error":{"code":503,"message":"No capacity available for model gemini-4-hydrogen-high on the server","status":"UNAVAILABLE"}}`)
	if !IsCapacityResponse(503, body) || IsCapacityResponse(429, body) || IsCapacityResponse(503, []byte(`{"error":"other"}`)) {
		t.Fatalf("capacity detection wrong")
	}
}

func TestRouting_ConfigValidation(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.FallbackRules = []config.FallbackRule{{Match: "hydrogen", Target: "hydrogen-fallback"}}
	if err := cfg.Validate(); err == nil {
		t.Errorf("self-matching rule must be rejected")
	}
	cfg.FallbackRules = userRules
	if err := cfg.Validate(); err != nil {
		t.Errorf("user rules must validate: %v", err)
	}
}

func TestRouting_ModelLessCallsFollowTheAccountThatActuallyWorks(t *testing.T) {
	ctx := context.Background()
	repo := pool()
	engine := newRulesEngine(repo)

	// Before anything is sent the IDE sees the preferred account.
	if acc, _ := engine.PickAccount(ctx, get(repo, "s1"), ""); acc.ID != "u" {
		t.Fatalf("startup view must be the preferred account, got %s", acc.ID)
	}
	// hydrogen has no capacity on u, then h1: the user's requests end up on h2.
	engine.HandleExhaustionKind(ctx, get(repo, "u"), "gemini-4-hydrogen-high", KindCapacity)
	engine.HandleExhaustionKind(ctx, get(repo, "h1"), "gemini-4-hydrogen-high", KindCapacity)
	acc, _ := engine.PickAccount(ctx, get(repo, "u"), "gemini-4-hydrogen-high")
	if acc.ID != "h2" {
		t.Fatalf("hydrogen should be served by h2, got %s", acc.ID)
	}
	// The IDE's model-list / quota calls must now show h2 (what really serves the user), not the exhausted favourite u.
	if acc, _ := engine.PickAccount(ctx, get(repo, "h2"), ""); acc.ID != "h2" {
		t.Fatalf("model-less call must follow the working account h2, got %s", acc.ID)
	}
	if active, _ := repo.GetActive(ctx); active.ID != "h2" {
		t.Fatalf("sticky active account must be h2, got %s", active.ID)
	}
}

func TestRouting_QuotaExhaustedPreferredAccountIsNotPinned(t *testing.T) {
	ctx := context.Background()
	repo := pool()
	engine := newRulesEngine(repo)
	engine.PickAccount(ctx, get(repo, "s1"), "gemini-4-neon-high") // last used: Gemini
	engine.HandleExhaustion(ctx, get(repo, "u"), "gemini-4-neon-high")
	if acc, _ := engine.PickAccount(ctx, get(repo, "u"), ""); acc.ID == "u" {
		t.Fatalf("an exhausted preferred account must not keep being shown/used")
	}
}

func TestSharedMarks_ImportSafety(t *testing.T) {
	ctx := context.Background()
	repo := pool()
	announced := 0
	engine := newRulesEngine(repo, WithMarkListener(func(SharedMark) { announced++ }))
	now := time.Now()

	n := engine.ImportMarks(ctx, []SharedMark{
		{Email: "U@X", Key: "cat:gemini", Until: now.Add(10 * time.Hour)}, // case-insensitive, capped
		{Email: "nobody@x", Key: "cat:gemini", Until: now.Add(time.Hour)}, // unknown account
		{Email: "h1@x", Key: "cat:gemini", Until: now.Add(-time.Minute)},  // already expired
		{Email: "h2@x", Key: "evil", Until: now.Add(time.Minute)},         // invalid key
	})
	if n != 1 || announced != 0 {
		t.Fatalf("expected exactly 1 applied mark and no re-announcement, got n=%d announced=%d", n, announced)
	}
	marks := engine.ExportMarks(ctx)
	if len(marks) != 1 || marks[0].Email != "u@x" || marks[0].Until.After(now.Add(holdMax+time.Second)) {
		t.Fatalf("imported mark must be capped at holdMax, got %+v", marks)
	}
	// A shorter mark never shortens an existing one.
	if engine.ImportMarks(ctx, []SharedMark{{Email: "u@x", Key: "cat:gemini", Until: now.Add(time.Minute)}}) != 0 {
		t.Fatalf("shorter mark must be ignored")
	}
	// The imported mark steers routing.
	if acc, _ := engine.PickAccount(ctx, get(repo, "s1"), "gemini-4-neon-high"); acc.ID == "u" {
		t.Fatalf("account blocked by a peer must be skipped")
	}
	// Locally learned marks are announced.
	engine.HandleExhaustion(ctx, get(repo, "h1"), "gemini-4-neon-high")
	if announced != 1 {
		t.Fatalf("local exhaustion must be announced once, got %d", announced)
	}
}

func TestRouting_GeminiQuotaIsPerModel(t *testing.T) {
	ctx := context.Background()
	repo := pool()
	engine := newRulesEngine(repo)
	// A background flash-lite call runs out of its (small) quota on u...
	engine.HandleExhaustion(ctx, get(repo, "u"), "gemini-3.5-flash-lite")
	// ...flash-lite moves on, but neon keeps using u.
	if acc, _ := engine.PickAccount(ctx, get(repo, "s1"), "gemini-3.5-flash-lite"); acc.ID == "u" {
		t.Fatalf("flash-lite must skip u")
	}
	if acc, _ := engine.PickAccount(ctx, get(repo, "s1"), "gemini-4-neon-high"); acc.ID != "u" {
		t.Fatalf("neon must not be blocked by flash-lite exhaustion, got %s", acc.ID)
	}
}

func TestRouting_ChainFallsThroughToHydrogenWhenNeonAndClaudeAreOut(t *testing.T) {
	ctx := context.Background()
	repo := pool()
	engine := newRulesEngine(repo)
	for _, id := range []string{"u", "h1", "h2", "s1", "s2"} {
		engine.HandleExhaustion(ctx, get(repo, id), "gemini-4-neon-high")
	}
	for _, id := range []string{"u", "h1", "h2"} {
		engine.HandleExhaustion(ctx, get(repo, id), "claude-opus-5-5-medium")
	}
	// New request: neon and Opus are out everywhere -> hydrogen.
	if acc, tgt := engine.PickAccount(ctx, get(repo, "s1"), "gemini-4-neon-high"); tgt != "gemini-4-hydrogen-high" || acc == nil {
		t.Fatalf("expected chain fallback to hydrogen, got %v %q", acc, tgt)
	}
	// In-flight neon request whose Opus fallback just hit 429 on the last heavy account -> hydrogen as well.
	action, target, next, err := engine.HandleExhaustion(WithOriginalModel(ctx, "gemini-4-neon-high"), get(repo, "h2"), "claude-opus-5-5-medium")
	if err != nil || action != ActionFallbackSecondary || target != "gemini-4-hydrogen-high" || next == nil {
		t.Fatalf("expected in-flight chain continuation to hydrogen, got action=%v target=%q next=%+v err=%v", action, target, next, err)
	}
}

func TestRouting_RespectsGeminiQuotaReportedInModelList(t *testing.T) {
	ctx := context.Background()
	repo := pool()
	until := time.Now().Add(time.Hour)
	lister := func(ctx context.Context, token string) ([]*domain.ModelInfo, error) {
		ms, err := rulesLister(ctx, token)
		if token == "heavy-u" {
			// The shared Gemini quota is gone: every listed Gemini model reports 0%.
			for _, m := range ms {
				if CategorizeModel(m.ID) == CategoryGemini {
					m.QuotaExhaustedUntil = until
				}
			}
			ms = append(ms, &domain.ModelInfo{ID: "gemini-3-flash", QuotaExhaustedUntil: until})
		}
		return ms, err
	}
	engine := newRulesEngine(repo, WithModelAvailability(lister))
	engine.prefetchPoolAvailability(ctx)
	if acc, _ := engine.PickAccount(ctx, get(repo, "s1"), "gemini-4-neon-high"); acc.ID == "u" {
		t.Fatalf("u reports 0%% Gemini in its model list and must be skipped without a doomed request")
	}
	if acc, _ := engine.PickAccount(ctx, get(repo, "s1"), "claude-opus-5-5-high"); acc.ID != "u" {
		t.Fatalf("Gemini quota-out must not affect Claude routing on u, got %s", acc.ID)
	}
}

// Regression: the fallback-chain path once re-acquired f.mu while holding it, freezing every request.
func TestRouting_ChainPathNeverDeadlocks(t *testing.T) {
	ctx := context.Background()
	repo := pool()
	engine := newRulesEngine(repo)
	for _, id := range []string{"u", "h1", "h2", "s1", "s2"} {
		engine.HandleExhaustion(ctx, get(repo, id), "gemini-4-neon-high")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, id := range []string{"u", "h1", "h2"} {
			engine.HandleExhaustion(WithOriginalModel(ctx, "gemini-4-neon-high"), get(repo, id), "claude-opus-5-5-medium") // walks the chain under the lock
		}
		engine.HandleExhaustion(ctx, get(repo, "h1"), "gemini-4-neon-high") // Gemini chain under the lock
		engine.PickAccount(ctx, get(repo, "s1"), "gemini-4-neon-high")      // and the unlocked variant
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("fallback chain path deadlocked")
	}
}

func TestRouting_DirectClaudeChoiceIsNeverSwappedToGemini(t *testing.T) {
	ctx := context.Background()
	repo := pool()
	engine := newRulesEngine(repo)
	for _, id := range []string{"u", "h1"} {
		engine.HandleExhaustion(ctx, get(repo, id), "claude-opus-5-5-medium")
	}
	// The user picked Opus directly: when it is out everywhere the pool reports exhaustion, no silent swap.
	_, target, next, err := engine.HandleExhaustion(WithOriginalModel(ctx, "claude-opus-5-5-medium"), get(repo, "h2"), "claude-opus-5-5-medium")
	if !errors.Is(err, domain.ErrNoAvailableAccount) || next != nil || target == "gemini-4-hydrogen-high" {
		t.Fatalf("direct Claude choice must not be swapped, got target=%q next=%+v err=%v", target, next, err)
	}
}

var userContinue = []string{"gemini-4-hydrogen-high", "gemini-3-flash", "claude-sonnet-5-5-medium"}

func TestContinueWith_DirectClaudeContinuesWithAvailableModel(t *testing.T) {
	ctx := context.Background()
	repo := pool()
	engine := newRulesEngine(repo, WithContinueWith(userContinue))
	for _, id := range []string{"u", "h1"} {
		engine.HandleExhaustion(ctx, get(repo, id), "claude-opus-5-5-high")
	}
	action, target, next, err := engine.HandleExhaustion(WithOriginalModel(ctx, "claude-opus-5-5-high"), get(repo, "h2"), "claude-opus-5-5-high")
	if err != nil || action != ActionFallbackSecondary || target != "gemini-4-hydrogen-high" || next == nil {
		t.Fatalf("429 on the last Claude account must continue with an available model, got action=%v target=%q next=%+v err=%v", action, target, next, err)
	}
}

func TestContinueWith_ModelWithoutRule(t *testing.T) {
	ctx := context.Background()
	repo := pool()
	engine := newRulesEngine(repo, WithContinueWith(userContinue))
	for _, id := range []string{"u", "h1", "h2", "s1", "s2"} {
		engine.HandleExhaustion(ctx, get(repo, id), "gemini-3.5-flash-lite")
	}
	if acc, tgt := engine.PickAccount(ctx, get(repo, "s1"), "gemini-3.5-flash-lite"); tgt != "gemini-4-hydrogen-high" || acc == nil {
		t.Fatalf("flash-lite out everywhere must continue with hydrogen, got %v %q", acc, tgt)
	}
}

func TestContinueWith_NeverFallsBackToTheFailedFamily(t *testing.T) {
	ctx := context.Background()
	repo := pool()
	engine := newRulesEngine(repo, WithContinueWith(userContinue))
	for _, id := range []string{"u", "h1", "h2", "s1", "s2"} {
		engine.HandleExhaustion(ctx, get(repo, id), "gemini-4-hydrogen-high")
	}
	for _, id := range []string{"u", "h1", "h2"} {
		engine.HandleExhaustion(ctx, get(repo, id), "claude-sonnet-5-5-medium")
	}
	// hydrogen (and its sonnet target) are out: skip "gemini-4-hydrogen-high" in continue_with, use 3-flash.
	if _, tgt := engine.PickAccount(ctx, get(repo, "s1"), "gemini-4-hydrogen-medium"); tgt != "gemini-3-flash" {
		t.Fatalf("expected gemini-3-flash, got %q", tgt)
	}
}

func TestContinueWith_EverythingOutStillReportsExhaustion(t *testing.T) {
	ctx := context.Background()
	repo := pool()
	engine := newRulesEngine(repo, WithContinueWith([]string{"gemini-3-flash"}))
	for _, id := range []string{"u", "h1", "h2", "s1", "s2"} {
		engine.HandleExhaustion(ctx, get(repo, id), "gemini-3-flash")
		engine.HandleExhaustion(ctx, get(repo, id), "gemini-3.5-flash-lite")
	}
	_, _, next, err := engine.HandleExhaustion(WithOriginalModel(ctx, "gemini-3.5-flash-lite"), get(repo, "s2"), "gemini-3.5-flash-lite")
	if !errors.Is(err, domain.ErrNoAvailableAccount) || next != nil {
		t.Fatalf("with nothing left the pool must report exhaustion, got next=%+v err=%v", next, err)
	}
}

func TestNotFoundStorm_ShortBlocksWhenManyAccountsSay404(t *testing.T) {
	ctx := context.Background()
	repo := pool()
	engine := newRulesEngine(repo)
	engine.HandleExhaustionKind(ctx, get(repo, "u"), "gemini-3-flash", KindUnavailable)
	engine.exhMu.Lock()
	first := engine.exhausted["u"]["model:gemini-3-flash"]
	engine.exhMu.Unlock()
	if time.Until(first) < 20*time.Minute {
		t.Fatalf("a single 404 should block for the long hold, got %v", time.Until(first))
	}
	engine.HandleExhaustionKind(ctx, get(repo, "h1"), "gemini-3-flash", KindUnavailable)
	engine.HandleExhaustionKind(ctx, get(repo, "h2"), "gemini-3-flash", KindUnavailable)
	engine.exhMu.Lock()
	defer engine.exhMu.Unlock()
	for _, id := range []string{"u", "h1", "h2"} {
		if left := time.Until(engine.exhausted[id]["model:gemini-3-flash"]); left > capacityHold+time.Second {
			t.Fatalf("404 storm must shorten %s's block to ~%v, got %v", id, capacityHold, left)
		}
	}
}

func TestResolveModelID_FollowsRenames(t *testing.T) {
	ctx := context.Background()
	repo := pool()
	lister := func(ctx context.Context, token string) ([]*domain.ModelInfo, error) {
		if token == "heavy-u" {
			return []*domain.ModelInfo{{ID: "claude-opus-5-6-medium"}, {ID: "claude-opus-5-6-high"}, {ID: "claude-sonnet-5-6-medium"}}, nil
		}
		return rulesLister(ctx, token)
	}
	engine := newRulesEngine(repo, WithModelAvailability(lister))
	engine.prefetchPoolAvailability(ctx)
	if got := engine.resolveModelID("claude-opus-5-5-medium"); got != "claude-opus-5-5-medium" {
		t.Fatalf("an ID that is still offered must be kept, got %q", got)
	}
	if got := engine.resolveModelID("claude-opus-5-4-low"); got != "claude-opus-5-4-low" {
		t.Fatalf("no same-level replacement offered: keep as is, got %q", got)
	}
	engine2 := NewFailoverEngine(repo, nil, nil, WithModelAvailability(func(ctx context.Context, token string) ([]*domain.ModelInfo, error) {
		return []*domain.ModelInfo{{ID: "claude-opus-5-6-medium"}, {ID: "claude-opus-6-0-medium"}, {ID: "claude-opus-6-0-high"}}, nil
	}), WithAccountPriority(userPriority))
	engine2.prefetchPoolAvailability(ctx)
	if got := engine2.resolveModelID("claude-opus-5-5-medium"); got != "claude-opus-6-0-medium" {
		t.Fatalf("renamed target must resolve to the newest same-level model, got %q", got)
	}
}

func TestAccountListCache_ReturnsPrivateCopies(t *testing.T) {
	ctx := context.Background()
	repo := pool()
	engine := newRulesEngine(repo)
	a, _ := engine.listAccounts(ctx)
	a[0].AccessToken = "mutated"
	b, _ := engine.listAccounts(ctx)
	for _, x := range b {
		if x.AccessToken == "mutated" {
			t.Fatal("cached accounts must not be shared with callers")
		}
	}
}

func TestRouting_PaidOnlyWithOnlyFreeAccountsLeftPicksNobody(t *testing.T) {
	ctx := context.Background()
	repo := pool()
	engine := newRulesEngine(repo, WithFallbackRules([]config.FallbackRule{{Match: "neon", Target: "claude-opus-5-5-medium", PaidOnly: true}}))
	for _, id := range []string{"u", "h1", "h2"} {
		engine.HandleExhaustion(ctx, get(repo, id), "gemini-4-neon-high")
		engine.HandleExhaustion(ctx, get(repo, id), "claude-opus-5-5-medium")
	}
	if acc, tgt := engine.PickAccount(ctx, get(repo, "s1"), "gemini-4-neon-high"); acc != nil {
		t.Fatalf("a paid-only model must not be sent with a free account's token, got %s %q", acc.ID, tgt)
	}
}

func TestRouting_OneExhaustedGeminiModelDoesNotBlockOthers(t *testing.T) {
	ctx := context.Background()
	repo := pool()
	until := time.Now().Add(time.Hour)
	lister := func(ctx context.Context, token string) ([]*domain.ModelInfo, error) {
		ms, err := rulesLister(ctx, token)
		if token == "heavy-u" {
			ms = append(ms, &domain.ModelInfo{ID: "gemini-2.5-pro", QuotaExhaustedUntil: until}, &domain.ModelInfo{ID: "gemini-2.5-flash"})
		}
		return ms, err
	}
	engine := newRulesEngine(repo, WithModelAvailability(lister))
	engine.prefetchPoolAvailability(ctx)
	if acc, _ := engine.PickAccount(ctx, get(repo, "s1"), "gemini-2.5-flash"); acc.ID != "u" {
		t.Fatalf("Pro at 0%% must not block Flash on u, got %s", acc.ID)
	}
	if acc, _ := engine.PickAccount(ctx, get(repo, "s1"), "gemini-2.5-pro"); acc.ID == "u" {
		t.Fatalf("u reports 0%% for Pro and must be skipped for Pro")
	}
}

func TestBucketCoversModel(t *testing.T) {
	pro := &cachedQuotaBucket{bucketIDLower: "gemini-2.5-pro", hasPro: true}
	shared := &cachedQuotaBucket{bucketIDLower: "gemini-5h"}
	if bucketCoversModel(pro, "", "gemini-2.5-flash") || !bucketCoversModel(pro, "", "gemini-2.5-pro") {
		t.Fatal("a Pro-only bucket must cover Pro and not Flash")
	}
	if !bucketCoversModel(shared, "", "gemini-2.5-flash") || !bucketCoversModel(shared, "", "neon") {
		t.Fatal("a family-wide bucket covers every model")
	}
}

func TestChainEntry_MapsRenamedTargetBackToItsChainPosition(t *testing.T) {
	ctx := context.Background()
	repo := pool()
	engine := NewFailoverEngine(repo, nil, nil, WithModelAvailability(func(ctx context.Context, token string) ([]*domain.ModelInfo, error) {
		return []*domain.ModelInfo{{ID: "claude-opus-6-0-medium"}, {ID: "gemini-4-hydrogen-high"}}, nil
	}), WithAccountPriority(userPriority))
	engine.prefetchPoolAvailability(ctx)
	chain := []string{"claude-opus-5-5-medium", "gemini-4-hydrogen-high"}
	if got := engine.chainEntry(chain, "claude-opus-6-0-medium"); got != "claude-opus-5-5-medium" {
		t.Fatalf("sent ID must map back to the configured entry, got %q", got)
	}
	if rest := chainAfter(chain, engine.chainEntry(chain, "claude-opus-6-0-medium")); len(rest) != 1 || rest[0] != "gemini-4-hydrogen-high" {
		t.Fatalf("chain must continue after the renamed target, got %v", rest)
	}
}

func TestRouting_ClaudeCapacityRetriesSkipModelBlockedAccounts(t *testing.T) {
	ctx := context.Background()
	repo := pool()
	engine := newRulesEngine(repo)
	_, _, next, err := engine.HandleExhaustionKind(ctx, get(repo, "u"), "claude-opus-5-5-high", KindCapacity)
	if err != nil || next == nil || next.ID == "u" {
		t.Fatalf("first capacity error must move off u, got %+v %v", next, err)
	}
	first := next.ID
	_, _, next, err = engine.HandleExhaustionKind(ctx, get(repo, first), "claude-opus-5-5-high", KindCapacity)
	if err != nil || next == nil || next.ID == "u" || next.ID == first {
		t.Fatalf("second capacity error must reach the third heavy account, not bounce back; got %+v %v", next, err)
	}
}

// Marks travel with the full model ID: a peer whose rules key neon as "neon" and one with no rules (key
// "gemini-4-neon-high") still block the same thing.
func TestSharedMarks_UseModelIDAcrossDifferentRules(t *testing.T) {
	ctx := context.Background()
	withRules := newRulesEngine(pool())
	var published []SharedMark
	withRules.markListener = func(m SharedMark) { published = append(published, m) }
	withRules.HandleExhaustion(ctx, get(withRules.accountRepo.(*mockAccountRepo), "u"), "gemini-4-neon-high")
	if len(published) != 1 || published[0].Key != "model:gemini-4-neon-high" || published[0].Since.IsZero() {
		t.Fatalf("expected the full model ID with a since time, got %+v", published)
	}
	for _, m := range withRules.ExportMarks(ctx) {
		if m.Key == "model:neon" {
			t.Fatalf("exported a local rule key: %+v", m)
		}
	}

	repo := pool()
	plain := NewFailoverEngine(repo, nil, nil, WithModelAvailability(rulesLister), WithAccountPriority(userPriority))
	plain.prefetchPoolAvailability(ctx)
	if n := plain.ImportMarks(ctx, published); n != 1 {
		t.Fatalf("import: %d", n)
	}
	if acc, _ := plain.PickAccount(ctx, get(repo, "u"), "gemini-4-neon-high"); acc.ID == "u" {
		t.Fatalf("the imported neon block must apply on an instance without rules")
	}
	// And the reverse: an instance with a neon rule maps the model ID onto its own key.
	repo2 := pool()
	ruled := newRulesEngine(repo2)
	ruled.ImportMarks(ctx, []SharedMark{{Email: "u@x", Key: "model:gemini-4-neon-high", Until: time.Now().Add(time.Hour), Since: time.Now()}})
	if !ruled.marked("u", modelKey("neon")) {
		t.Fatalf("model ID must map to the local rule key")
	}
}

// After a pool-wide shortening (likely Google incident), a peer's older copy of a long block must not bring
// it back, while a fresh exhaustion is still accepted.
func TestSharedMarks_StaleCopyCannotUndoShortening(t *testing.T) {
	ctx := context.Background()
	repo := pool()
	engine := newRulesEngine(repo)
	before := time.Now().Add(-time.Minute)
	engine.shortenModelBlocks(modelKey("neon"), time.Now().Add(capacityHold))

	engine.ImportMarks(ctx, []SharedMark{{Email: "u@x", Key: "model:gemini-4-neon-high", Until: time.Now().Add(3 * time.Hour), Since: before}})
	engine.exhMu.Lock()
	got := engine.exhausted["u"][modelKey("neon")]
	engine.exhMu.Unlock()
	if got.After(time.Now().Add(capacityHold + time.Second)) {
		t.Fatalf("stale copy restored a long block: until %v", got)
	}
	engine.ImportMarks(ctx, []SharedMark{{Email: "u@x", Key: "model:gemini-4-neon-high", Until: time.Now().Add(3 * time.Hour), Since: time.Now().Add(time.Second)}})
	engine.exhMu.Lock()
	got = engine.exhausted["u"][modelKey("neon")]
	engine.exhMu.Unlock()
	if got.Before(time.Now().Add(holdMax - time.Minute)) {
		t.Fatalf("a new exhaustion after the shortening must be accepted, got until %v", got)
	}
}

func TestSetRouting_HotSwapsPriorityAndForcePrimary(t *testing.T) {
	ctx := context.Background()
	repo := pool()
	engine := newRulesEngine(repo)
	if acc, _ := engine.PickAccount(ctx, get(repo, "s1"), "claude-opus-5-5-high"); acc.ID != "u" {
		t.Fatalf("u is first by priority, got %s", acc.ID)
	}
	engine.SetRouting([]string{"h2@x", "u@x"}, nil, false)
	if acc, _ := engine.PickAccount(ctx, get(repo, "s1"), "claude-opus-5-5-high"); acc.ID != "h2" {
		t.Fatalf("new priority must apply at once, got %s", acc.ID)
	}
	if engine.shouldForcePrimary("gemini-2.5-flash") {
		t.Fatal("force_primary=false must apply at once")
	}
}
