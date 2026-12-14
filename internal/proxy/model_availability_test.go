package proxy

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Muriel-Gasparini/antigravity-account-switcher/internal/domain"
)

// entitlementLister simulates Cloud Code PA's fetchAvailableModels keyed by access token.
// Tokens prefixed "heavy" see working Claude models; "swarm" tokens only see "-disabled" placeholders.
func entitlementLister(ctx context.Context, token string) ([]*domain.ModelInfo, error) {
	switch {
	case len(token) >= 5 && token[:5] == "heavy":
		return []*domain.ModelInfo{
			{ID: "claude-sonnet-5-5-high"},
			{ID: "gemini-2.5-flash"},
		}, nil
	case len(token) >= 5 && token[:5] == "swarm":
		return []*domain.ModelInfo{
			{ID: "claude-sonnet-5-5-disabled"},
			{ID: "gemini-2.5-flash"},
		}, nil
	default:
		return nil, errors.New("lookup failed")
	}
}

func newEntitlementEngine(repo *mockAccountRepo, fallback bool) *FailoverEngine {
	return NewFailoverEngine(repo, nil, nil,
		WithModelFallback("gemini-2.5-pro", "claude-sonnet-5-5-high", fallback),
		WithModelAvailability(entitlementLister),
	)
}

func TestFallback_SkipsSecondaryWhenAccountNotEntitled(t *testing.T) {
	ctx := context.Background()
	repo := newMockAccountRepo()
	swarm := &domain.Account{ID: "s1", Email: "s1@x", AccessToken: "swarm-1", Status: domain.AccountStatusActive, IsActive: true}
	repo.addAccount(swarm)

	engine := newEntitlementEngine(repo, true)
	action, _, _, _ := engine.HandleExhaustion(ctx, swarm, "gemini-2.5-pro")
	if action == ActionFallbackSecondary {
		t.Fatalf("must not fall back to Claude on an account where Claude is disabled")
	}
}

func TestFallback_AllowsSecondaryWhenAccountEntitled(t *testing.T) {
	ctx := context.Background()
	repo := newMockAccountRepo()
	heavy := &domain.Account{ID: "h1", Email: "h1@x", AccessToken: "heavy-1", Status: domain.AccountStatusActive, IsActive: true}
	repo.addAccount(heavy)

	engine := newEntitlementEngine(repo, true)
	action, target, _, err := engine.HandleExhaustion(ctx, heavy, "gemini-2.5-pro")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if action != ActionFallbackSecondary || target != "claude-sonnet-5-5-high" {
		t.Fatalf("expected fallback to Claude on entitled account, got %v -> %q", action, target)
	}
}

func TestFallback_FailsOpenWhenLookupFails(t *testing.T) {
	ctx := context.Background()
	repo := newMockAccountRepo()
	acc := &domain.Account{ID: "u1", Email: "u1@x", AccessToken: "unknown-token", Status: domain.AccountStatusActive, IsActive: true}
	repo.addAccount(acc)

	engine := newEntitlementEngine(repo, true)
	action, _, _, _ := engine.HandleExhaustion(ctx, acc, "gemini-2.5-pro")
	if action != ActionFallbackSecondary {
		t.Fatalf("lookup failure must preserve legacy behaviour (fail open), got %v", action)
	}
}

func TestRotation_SkipsAccountsThatCannotServeModelFamily(t *testing.T) {
	ctx := context.Background()
	repo := newMockAccountRepo()
	now := time.Now().UTC()

	exhausted := &domain.Account{ID: "h0", Email: "h0@x", AccessToken: "heavy-0", Status: domain.AccountStatusActive, IsActive: true, UpdatedAt: now}
	// Swarm account is the LRU candidate (oldest), but cannot serve Claude.
	swarm := &domain.Account{ID: "s1", Email: "s1@x", AccessToken: "swarm-1", Status: domain.AccountStatusActive, UpdatedAt: now.Add(-3 * time.Hour)}
	heavy := &domain.Account{ID: "h2", Email: "h2@x", AccessToken: "heavy-2", Status: domain.AccountStatusActive, UpdatedAt: now.Add(-1 * time.Hour)}
	repo.addAccount(exhausted)
	repo.addAccount(swarm)
	repo.addAccount(heavy)

	engine := newEntitlementEngine(repo, true)
	// Claude (secondary) request exhausted -> total exhaustion -> rotate for the Claude family.
	action, _, next, err := engine.HandleExhaustion(ctx, exhausted, "claude-sonnet-5-5-high")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if action != ActionRotateAccount || next == nil || next.ID != "h2" {
		t.Fatalf("expected rotation to entitled heavy account h2, got action=%v next=%+v", action, next)
	}
}

func TestRotation_NoEntitledAccountReportsPoolExhausted(t *testing.T) {
	ctx := context.Background()
	repo := newMockAccountRepo()
	exhausted := &domain.Account{ID: "h0", Email: "h0@x", AccessToken: "heavy-0", Status: domain.AccountStatusActive, IsActive: true}
	swarm := &domain.Account{ID: "s1", Email: "s1@x", AccessToken: "swarm-1", Status: domain.AccountStatusActive}
	repo.addAccount(exhausted)
	repo.addAccount(swarm)

	engine := newEntitlementEngine(repo, true)
	_, _, next, err := engine.HandleExhaustion(ctx, exhausted, "claude-sonnet-5-5-high")
	if !errors.Is(err, domain.ErrNoAvailableAccount) || next != nil {
		t.Fatalf("expected ErrNoAvailableAccount when only non-Claude accounts remain, got next=%+v err=%v", next, err)
	}
}

func TestRotation_GeminiStillUsesAnyAccount(t *testing.T) {
	ctx := context.Background()
	repo := newMockAccountRepo()
	exhausted := &domain.Account{ID: "h0", Email: "h0@x", AccessToken: "heavy-0", Status: domain.AccountStatusActive, IsActive: true}
	swarm := &domain.Account{ID: "s1", Email: "s1@x", AccessToken: "swarm-1", Status: domain.AccountStatusActive}
	repo.addAccount(exhausted)
	repo.addAccount(swarm)

	engine := newEntitlementEngine(repo, false)
	_, _, next, err := engine.HandleExhaustion(ctx, exhausted, "gemini-2.5-pro")
	if err != nil || next == nil || next.ID != "s1" {
		t.Fatalf("Gemini rotation must still be able to use swarm accounts, got next=%+v err=%v", next, err)
	}
}

func TestBuildModelAvailEntry(t *testing.T) {
	now := time.Now()
	e := buildModelAvailEntry([]*domain.ModelInfo{{ID: "claude-opus-5-5-disabled"}, {ID: "gemini-3-flash"}}, now)
	if !e.known || e.enabled[CategoryClaudeGPT] || !e.enabled[CategoryGemini] {
		t.Fatalf("unexpected entry: %+v", e)
	}
	if empty := buildModelAvailEntry(nil, now); empty.known {
		t.Fatalf("empty listing must not be treated as known")
	}
}

// The handler resends the original (Gemini) request after a secondary (Claude) failure, so rotation must pick an
// account that serves the original model, even one without Claude.
func TestRotation_PicksAccountForResentOriginalModel(t *testing.T) {
	repo := newMockAccountRepo()
	exhausted := &domain.Account{ID: "h0", Email: "h0@x", AccessToken: "heavy-0", Status: domain.AccountStatusActive, IsActive: true}
	swarm := &domain.Account{ID: "s1", Email: "s1@x", AccessToken: "swarm-1", Status: domain.AccountStatusActive}
	repo.addAccount(exhausted)
	repo.addAccount(swarm)

	engine := newEntitlementEngine(repo, true)
	ctx := WithOriginalModel(context.Background(), "gemini-3.1-pro-high")
	_, _, next, err := engine.HandleExhaustion(ctx, exhausted, "claude-sonnet-5-5-high")
	if err != nil || next == nil || next.ID != "s1" {
		t.Fatalf("expected the Gemini-capable account s1 for the resent request, got next=%+v err=%v", next, err)
	}
}

func TestGeminiQuotaOut_ExactIDDecidesAlone(t *testing.T) {
	f := NewFailoverEngine(newMockAccountRepo(), nil, nil, WithModelAvailability(entitlementLister))
	now := time.Now()
	f.storeModelAvail("a", buildModelAvailEntry([]*domain.ModelInfo{
		{ID: "gemini-4-hydrogen", QuotaExhaustedUntil: now.Add(time.Hour)},
		{ID: "gemini-4-hydrogen-sonar"},
	}, now))
	if !f.geminiQuotaOut("a", "gemini-4-hydrogen") {
		t.Fatal("the exact model is out; a sibling whose ID contains it must not make it look available")
	}
	if f.geminiQuotaOut("a", "gemini-4-hydrogen-sonar") {
		t.Fatal("the sibling has quota")
	}
}

func TestPriorityMap_ConsecutivePositions(t *testing.T) {
	m := *priorityMap([]string{"a@x", "A@x", " ", "b@x"})
	if m["a@x"] != 0 || m["b@x"] != 1 || len(m) != 2 {
		t.Fatalf("duplicates and blanks must not leave gaps, got %v", m)
	}
}
